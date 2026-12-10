package compaction

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"sync"

	"github.com/ijaidev/gojent/core/agent"
	"github.com/ijaidev/gojent/core/llm"
	"github.com/ijaidev/gojent/core/session"
)

var (
	// ErrNilStore is returned when a nil session.Store is provided or a Store
	// wrapper is invoked on a nil receiver.
	ErrNilStore = errors.New("compaction: session store is nil")
	// ErrNilCheckpointStore is returned when a nil CheckpointStore is provided
	// or a MemoryCheckpointStore is invoked on a nil receiver.
	ErrNilCheckpointStore = errors.New("compaction: checkpoint store is nil")
	// ErrInvalidCheckpoint is returned when a checkpoint has an out-of-range
	// offset or an invalid compacted transcript.
	ErrInvalidCheckpoint = errors.New("compaction: invalid checkpoint")
)

var (
	_ CheckpointStore = (*MemoryCheckpointStore)(nil)
	_ session.Store   = (*Store)(nil)
	_ agent.Compactor = (*CheckpointingCompactor)(nil)
)

// Checkpoint captures a compacted transcript snapshot covering raw messages
// [0:Offset) in an underlying session.Store.
type Checkpoint struct {
	// Offset is the number of raw messages in the underlying session.Store
	// covered by Messages.
	Offset int `json:"offset"`
	// PrefixHash optionally binds the checkpoint to the canonical content hash
	// of raw[:Offset] so a deleted and recreated session cannot resurrect a
	// stale checkpoint.
	PrefixHash string `json:"prefix_hash,omitempty"`
	// Messages is the compacted transcript materialized in place of
	// raw[:Offset].
	Messages []llm.Message `json:"messages"`
}

// CheckpointStore persists non-destructive compaction checkpoints isolated by
// both Session.ID and Session.ResourceID.
type CheckpointStore interface {
	// LoadCheckpoint returns the latest checkpoint for sess, if any.
	LoadCheckpoint(ctx context.Context, sess session.Session) (Checkpoint, bool, error)
	// SaveCheckpoint atomically records cp for sess, replacing any earlier
	// checkpoint for that session.
	SaveCheckpoint(ctx context.Context, sess session.Session, cp Checkpoint) error
}

type sessionKey struct {
	id         string
	resourceID string
}

func keyOf(sess session.Session) sessionKey {
	return sessionKey{id: sess.ID, resourceID: sess.ResourceID}
}

// MemoryCheckpointStore is a thread-safe in-memory CheckpointStore that
// deep-clones checkpoint transcripts on save and load and isolates checkpoints
// by both Session.ID and Session.ResourceID.
type MemoryCheckpointStore struct {
	mu          sync.RWMutex
	checkpoints map[sessionKey]Checkpoint
	locks       *sessionLocks
}

// NewMemoryCheckpointStore constructs an empty in-memory CheckpointStore.
func NewMemoryCheckpointStore() *MemoryCheckpointStore {
	return &MemoryCheckpointStore{
		checkpoints: make(map[sessionKey]Checkpoint),
		locks:       newSessionLocks(),
	}
}

func (m *MemoryCheckpointStore) sessionLocks() *sessionLocks {
	if m == nil {
		return nil
	}
	m.mu.RLock()
	locks := m.locks
	m.mu.RUnlock()
	if locks != nil {
		return locks
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.locks == nil {
		m.locks = newSessionLocks()
	}
	return m.locks
}

// LoadCheckpoint implements CheckpointStore.
func (m *MemoryCheckpointStore) LoadCheckpoint(ctx context.Context, sess session.Session) (Checkpoint, bool, error) {
	if m == nil {
		return Checkpoint{}, false, ErrNilCheckpointStore
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return Checkpoint{}, false, err
	}
	if err := sess.Validate(); err != nil {
		return Checkpoint{}, false, err
	}

	m.mu.RLock()
	defer m.mu.RUnlock()

	cp, ok := m.checkpoints[keyOf(sess)]
	if !ok {
		return Checkpoint{}, false, nil
	}
	return cloneCheckpoint(cp), true, nil
}

// SaveCheckpoint implements CheckpointStore.
func (m *MemoryCheckpointStore) SaveCheckpoint(ctx context.Context, sess session.Session, cp Checkpoint) error {
	if m == nil {
		return ErrNilCheckpointStore
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := sess.Validate(); err != nil {
		return err
	}
	if err := validateCheckpoint(cp); err != nil {
		return err
	}

	cloned := cloneCheckpoint(cp)
	key := keyOf(sess)

	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if m.checkpoints == nil {
		m.checkpoints = make(map[sessionKey]Checkpoint)
	}
	m.checkpoints[key] = cloned
	return nil
}

// Store wraps an underlying session.Store with non-destructive checkpoint
// materialization backed by a CheckpointStore.
//
// Append forwards raw messages directly to the underlying store without
// modification, while Load materializes the latest checkpointed transcript
// followed by any raw messages appended after the checkpoint offset.
type Store struct {
	base        session.Store
	checkpoints CheckpointStore
	locks       *sessionLocks
}

// WrapStore wraps base with non-destructive checkpoint materialization backed by
// checkpoints.
func WrapStore(base session.Store, checkpoints CheckpointStore) (*Store, error) {
	if isNilValue(base) {
		return nil, ErrNilStore
	}
	locks := resolveSessionLocks(base, checkpoints)
	base = unwrapBaseStore(base)
	if isNilValue(base) {
		return nil, ErrNilStore
	}
	if isNilValue(checkpoints) {
		return nil, ErrNilCheckpointStore
	}
	return &Store{
		base:        base,
		checkpoints: checkpoints,
		locks:       locks,
	}, nil
}

// Load implements session.Store.
//
// It loads the full raw transcript from the underlying store and, when a valid
// checkpoint exists within bounds, materializes the checkpoint messages
// followed by raw messages appended after Checkpoint.Offset.
func (s *Store) Load(ctx context.Context, sess session.Session) ([]llm.Message, error) {
	if s == nil || isNilValue(s.base) {
		return nil, ErrNilStore
	}
	if isNilValue(s.checkpoints) {
		return nil, ErrNilCheckpointStore
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := sess.Validate(); err != nil {
		return nil, err
	}

	raw, err := s.base.Load(ctx, sess)
	if err != nil {
		return nil, err
	}

	cp, ok, err := s.checkpoints.LoadCheckpoint(ctx, sess)
	if err != nil {
		return nil, err
	}
	if !ok || cp.Offset <= 0 || cp.Offset > len(raw) || len(cp.Messages) == 0 {
		return raw, nil
	}
	if err := validateCheckpointMessages(cp.Messages); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidCheckpoint, err)
	}
	if cp.PrefixHash != "" {
		rawHash, hashErr := hashMessages(raw[:cp.Offset])
		if hashErr != nil {
			return nil, fmt.Errorf("compaction: hash raw prefix: %w", hashErr)
		}
		if rawHash != cp.PrefixHash {
			// Underlying session history was reset or reused; ignore stale checkpoint.
			return raw, nil
		}
	}

	tail := raw[cp.Offset:]
	out := make([]llm.Message, 0, len(cp.Messages)+len(tail))
	out = append(out, llm.CloneMessages(cp.Messages)...)
	out = append(out, llm.CloneMessages(tail)...)
	return out, nil
}

// Append implements session.Store by delegating directly to the underlying
// store without rewriting or deleting existing raw history.
func (s *Store) Append(ctx context.Context, sess session.Session, messages ...llm.Message) error {
	if s == nil || isNilValue(s.base) {
		return ErrNilStore
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := sess.Validate(); err != nil {
		return err
	}
	if len(messages) == 0 {
		return session.ErrMessagesRequired
	}
	return s.base.Append(ctx, sess, messages...)
}

// Compactor wraps inner so successful compactions atomically record a
// checkpoint against the Store's underlying raw store and CheckpointStore.
func (s *Store) Compactor(inner agent.Compactor) (*CheckpointingCompactor, error) {
	if s == nil || isNilValue(s.base) {
		return nil, ErrNilStore
	}
	if isNilValue(s.checkpoints) {
		return nil, ErrNilCheckpointStore
	}
	return newCheckpointingCompactor(s.base, s.checkpoints, inner, s.locks)
}

// CheckpointingCompactor wraps an inner agent.Compactor to persist atomic,
// non-destructive checkpoints after successful compactions.
type CheckpointingCompactor struct {
	base        session.Store
	checkpoints CheckpointStore
	inner       agent.Compactor
	locks       *sessionLocks
}

// NewCheckpointingCompactor wraps inner so successful compactions record a
// checkpoint in checkpoints indexed against the raw message count in base.
//
// base must be the underlying raw session.Store (if a wrapped *Store is passed,
// its underlying raw store is used automatically).
func NewCheckpointingCompactor(base session.Store, checkpoints CheckpointStore, inner agent.Compactor) (*CheckpointingCompactor, error) {
	return newCheckpointingCompactor(base, checkpoints, inner, resolveSessionLocks(base, checkpoints))
}

func newCheckpointingCompactor(base session.Store, checkpoints CheckpointStore, inner agent.Compactor, locks *sessionLocks) (*CheckpointingCompactor, error) {
	if isNilValue(base) {
		return nil, ErrNilStore
	}
	base = unwrapBaseStore(base)
	if isNilValue(base) {
		return nil, ErrNilStore
	}
	if isNilValue(checkpoints) {
		return nil, ErrNilCheckpointStore
	}
	if isNilValue(inner) {
		return nil, ErrNilCompactor
	}
	if locks == nil {
		locks = newSessionLocks()
	}
	return &CheckpointingCompactor{
		base:        base,
		checkpoints: checkpoints,
		inner:       inner,
		locks:       locks,
	}, nil
}

// Compact implements agent.Compactor.
//
// When a valid active session is present in req.Session or ctx, Compact records
// the raw message count from base before invoking inner. Only if inner succeeds
// with Compacted: true, ctx has not been canceled, and the compacted transcript
// passes validation is a checkpoint atomically saved.
func (c *CheckpointingCompactor) Compact(ctx context.Context, req agent.CompactionRequest) (agent.CompactionResult, error) {
	if c == nil || isNilValue(c.inner) {
		return agent.CompactionResult{}, ErrNilCompactor
	}
	if isNilValue(c.base) {
		return agent.CompactionResult{}, ErrNilStore
	}
	if isNilValue(c.checkpoints) {
		return agent.CompactionResult{}, ErrNilCheckpointStore
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return agent.CompactionResult{}, err
	}

	sess, hasSess, err := resolveCompactionSession(ctx, req.Session)
	if err != nil {
		return agent.CompactionResult{}, err
	}

	var (
		rawOffset  int
		prefixHash string
	)
	if hasSess {
		raw, loadErr := c.base.Load(ctx, sess)
		if loadErr != nil {
			return agent.CompactionResult{}, loadErr
		}
		if err := ctx.Err(); err != nil {
			return agent.CompactionResult{}, err
		}
		existing, hasExisting, cpErr := c.checkpoints.LoadCheckpoint(ctx, sess)
		if cpErr != nil {
			return agent.CompactionResult{}, cpErr
		}
		if err := ctx.Err(); err != nil {
			return agent.CompactionResult{}, err
		}
		rawOffset = resolveRawOffset(raw, req.Messages, existing, hasExisting)
		if rawOffset > 0 {
			var hashErr error
			prefixHash, hashErr = hashMessages(raw[:rawOffset])
			if hashErr != nil {
				return agent.CompactionResult{}, fmt.Errorf("compaction: hash raw prefix: %w", hashErr)
			}
		}
	}

	innerReq := agent.CompactionRequest{
		Step:      req.Step,
		Trigger:   req.Trigger,
		Messages:  llm.CloneMessages(req.Messages),
		Model:     req.Model,
		Limits:    req.Limits,
		LastUsage: req.LastUsage,
		Session:   cloneSession(req.Session),
	}
	res, compactErr := c.inner.Compact(ctx, innerReq)
	if ctxErr := ctx.Err(); ctxErr != nil {
		if compactErr != nil && errors.Is(compactErr, ctxErr) {
			return agent.CompactionResult{Usage: res.Usage}, compactErr
		}
		return agent.CompactionResult{Usage: res.Usage}, ctxErr
	}
	if compactErr != nil {
		return agent.CompactionResult{Usage: res.Usage}, compactErr
	}
	if !res.Compacted {
		return agent.CompactionResult{Compacted: false, Usage: res.Usage}, nil
	}

	if validErr := validateCheckpointMessages(res.Messages); validErr != nil {
		return agent.CompactionResult{Usage: res.Usage}, fmt.Errorf("%w: %w", ErrInvalidCheckpoint, validErr)
	}

	cloned := llm.CloneMessages(res.Messages)
	if hasSess && rawOffset > 0 {
		if saveErr := c.saveCheckpoint(ctx, sess, Checkpoint{
			Offset:     rawOffset,
			PrefixHash: prefixHash,
			Messages:   llm.CloneMessages(cloned),
		}); saveErr != nil {
			return agent.CompactionResult{Usage: res.Usage}, saveErr
		}
	}

	return agent.CompactionResult{
		Messages:  cloned,
		Compacted: true,
		Usage:     res.Usage,
	}, nil
}

func (c *CheckpointingCompactor) saveCheckpoint(ctx context.Context, sess session.Session, cp Checkpoint) error {
	unlock := c.locks.lock(keyOf(sess))
	defer unlock()

	if err := ctx.Err(); err != nil {
		return err
	}
	existing, ok, err := c.checkpoints.LoadCheckpoint(ctx, sess)
	if err != nil {
		return err
	}
	if ok && existing.Offset >= cp.Offset {
		raw, err := c.base.Load(ctx, sess)
		if err != nil {
			return err
		}
		if existing.Offset <= len(raw) && checkpointMatchesPrefix(existing, raw) {
			// A newer or equal-offset concurrent compaction already checkpointed
			// this raw transcript prefix; avoid regressing or clobbering it.
			return nil
		}
	}
	return c.checkpoints.SaveCheckpoint(ctx, sess, cp)
}

func unwrapBaseStore(base session.Store) session.Store {
	for {
		wrapped, ok := base.(*Store)
		if !ok || wrapped == nil {
			return base
		}
		base = wrapped.base
	}
}

func resolveCompactionSession(ctx context.Context, reqSession *session.Session) (session.Session, bool, error) {
	if reqSession != nil {
		if err := reqSession.Validate(); err != nil {
			return session.Session{}, false, err
		}
		return *reqSession, true, nil
	}
	if sess, ok := session.FromContext(ctx); ok {
		if err := sess.Validate(); err != nil {
			return session.Session{}, false, err
		}
		return sess, true, nil
	}
	return session.Session{}, false, nil
}

func cloneCheckpoint(cp Checkpoint) Checkpoint {
	return Checkpoint{
		Offset:     cp.Offset,
		PrefixHash: cp.PrefixHash,
		Messages:   llm.CloneMessages(cp.Messages),
	}
}

func hashMessages(messages []llm.Message) (string, error) {
	h := sha256.New()
	for i := range messages {
		encoded, err := llm.MarshalMessage(messages[i])
		if err != nil {
			return "", err
		}
		_, _ = fmt.Fprintf(h, "%d:", len(encoded))
		_, _ = h.Write(encoded)
		_, _ = h.Write([]byte{'\n'})
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func checkpointMatchesPrefix(cp Checkpoint, raw []llm.Message) bool {
	if cp.Offset <= 0 || cp.Offset > len(raw) {
		return false
	}
	if cp.PrefixHash == "" {
		return true
	}
	got, err := hashMessages(raw[:cp.Offset])
	return err == nil && got == cp.PrefixHash
}

type checkpointLocker interface {
	sessionLocks() *sessionLocks
}

func resolveSessionLocks(base session.Store, checkpoints CheckpointStore) *sessionLocks {
	if locker, ok := checkpoints.(checkpointLocker); ok {
		if locks := locker.sessionLocks(); locks != nil {
			return locks
		}
	}
	if wrapped, ok := base.(*Store); ok && wrapped != nil && wrapped.locks != nil && wrapped.checkpoints == checkpoints {
		return wrapped.locks
	}
	return newSessionLocks()
}

// resolveRawOffset maps reqMessages back to the exact prefix length of raw
// covered by the compaction request, preventing concurrently appended messages
// beyond reqMessages from being skipped by the saved checkpoint.
func resolveRawOffset(raw, reqMessages []llm.Message, existing Checkpoint, hasExisting bool) int {
	if len(raw) == 0 || len(reqMessages) == 0 {
		return 0
	}
	if hasExisting && existing.Offset > 0 && existing.Offset <= len(raw) && checkpointMatchesPrefix(existing, raw) {
		if len(existing.Messages) > 0 && len(reqMessages) >= len(existing.Messages) && messagesEqual(reqMessages[:len(existing.Messages)], existing.Messages) {
			tail := reqMessages[len(existing.Messages):]
			return existing.Offset + commonPrefixLen(raw[existing.Offset:], tail)
		}
	}
	return commonPrefixLen(raw, reqMessages)
}

func commonPrefixLen(a, b []llm.Message) int {
	limit := min(len(a), len(b))
	matched := 0
	for matched < limit {
		if !messageEqual(a[matched], b[matched]) {
			break
		}
		matched++
	}
	return matched
}

func messagesEqual(a, b []llm.Message) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if !messageEqual(a[i], b[i]) {
			return false
		}
	}
	return true
}

func messageEqual(a, b llm.Message) bool {
	ea, errA := llm.MarshalMessage(a)
	eb, errB := llm.MarshalMessage(b)
	return errA == nil && errB == nil && bytes.Equal(ea, eb)
}

func validateCheckpoint(cp Checkpoint) error {
	if cp.Offset <= 0 {
		return fmt.Errorf("%w: offset must be positive, got %d", ErrInvalidCheckpoint, cp.Offset)
	}
	if err := validateCheckpointMessages(cp.Messages); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidCheckpoint, err)
	}
	return nil
}

func validateCheckpointMessages(messages []llm.Message) error {
	if len(messages) == 0 {
		return fmt.Errorf("%w: empty messages", llm.ErrInvalidMessage)
	}
	for i := range messages {
		for j, part := range messages[i].Content {
			if err := validateCheckpointPart(part); err != nil {
				return fmt.Errorf("message %d content[%d]: %w", i, j, err)
			}
		}
	}
	if err := llm.ValidateTranscript(messages); err != nil {
		return err
	}
	if last := messages[len(messages)-1]; last.Role == llm.RoleAssistant {
		for _, call := range last.ToolCalls() {
			switch call.EffectiveKind() {
			case llm.ToolKindFunction, llm.ToolKindCustom, llm.ToolKindMCP:
				return fmt.Errorf("%w: unresolved trailing tool call %q", llm.ErrInvalidMessage, call.CallID)
			}
		}
	}
	return nil
}

func validateCheckpointPart(part llm.Part) error {
	if isNilValue(part) {
		return fmt.Errorf("%w: nil part", llm.ErrInvalidMessage)
	}
	if result, ok := part.(*llm.ToolResultPart); ok {
		for j, nested := range result.Content {
			if isNilValue(nested) {
				return fmt.Errorf("tool result content[%d]: %w: nil part", j, llm.ErrInvalidMessage)
			}
		}
	}
	return nil
}

type lockEntry struct {
	mu   sync.Mutex
	refs int
}

type sessionLocks struct {
	mu      sync.Mutex
	entries map[sessionKey]*lockEntry
}

func newSessionLocks() *sessionLocks {
	return &sessionLocks{
		entries: make(map[sessionKey]*lockEntry),
	}
}

func (l *sessionLocks) lock(key sessionKey) func() {
	if l == nil {
		return func() {}
	}
	l.mu.Lock()
	if l.entries == nil {
		l.entries = make(map[sessionKey]*lockEntry)
	}
	entry, ok := l.entries[key]
	if !ok {
		entry = &lockEntry{}
		l.entries[key] = entry
	}
	entry.refs++
	l.mu.Unlock()

	entry.mu.Lock()
	return func() {
		entry.mu.Unlock()
		l.mu.Lock()
		entry.refs--
		if entry.refs == 0 {
			delete(l.entries, key)
		}
		l.mu.Unlock()
	}
}
