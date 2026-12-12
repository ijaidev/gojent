package acp

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"time"

	"github.com/ijaidev/gojent/codjent/internal/app"
)

// listSessions returns persisted threads newest-first, optionally filtered by
// cwd and paged with an opaque cursor from a previous response.
func (s *Server) listSessions(ctx context.Context, raw json.RawMessage) (any, *rpcError) {
	var params listSessionsParams
	if rpcErr := decodeOptionalParams(raw, &params); rpcErr != nil {
		return nil, rpcErr
	}

	filter := app.ThreadFilter{Limit: app.DefaultThreadPageLimit}
	if cwd := strings.TrimSpace(params.Cwd); cwd != "" {
		if !filepath.IsAbs(cwd) {
			return nil, invalidParams("cwd must be an absolute path")
		}
		filter.Cwd = filepath.Clean(cwd)
	}
	if params.Cursor != "" {
		cursor, rpcErr := decodeThreadCursor(params.Cursor)
		if rpcErr != nil {
			return nil, rpcErr
		}
		filter.After = cursor
	}

	page, err := s.service.ListThreadsFiltered(ctx, filter)
	if err != nil {
		return nil, mapAppError(err, "")
	}
	result := sessionList{Sessions: make([]sessionInfo, 0, len(page.Threads))}
	for _, thread := range page.Threads {
		result.Sessions = append(result.Sessions, sessionInfo{
			SessionID:             thread.ID,
			Cwd:                   thread.Cwd,
			AdditionalDirectories: append([]string(nil), thread.AdditionalDirs...),
			Title:                 thread.Title,
			UpdatedAt:             thread.UpdatedAt.UTC().Format(time.RFC3339Nano),
		})
	}
	if page.Next != nil {
		result.NextCursor = encodeThreadCursor(page.Next)
	}
	return result, nil
}

// resumeSession restores a persisted thread, reconnects the requested MCP
// servers, and replays stored history when replayFrom asks for it.
func (s *Server) resumeSession(ctx context.Context, raw json.RawMessage) (any, *rpcError) {
	var params resumeSessionParams
	if rpcErr := decodeParams(raw, &params); rpcErr != nil {
		return nil, rpcErr
	}
	if strings.TrimSpace(params.SessionID) == "" {
		return nil, invalidParams("sessionId is required")
	}
	if rpcErr := s.rejectIfChildSession(ctx, params.SessionID); rpcErr != nil {
		return nil, rpcErr
	}
	replay := false
	if params.ReplayFrom != nil {
		if params.ReplayFrom.Type != replayFromStart {
			return nil, invalidParams("unsupported replayFrom type %q", params.ReplayFrom.Type)
		}
		replay = true
	}

	// A resume on this connection replaces the previous runtime state. An
	// active run or compaction cannot be resynchronized safely: reject before
	// reading history so a committed replacement cannot be replayed stale.
	existing := s.lookupSession(params.SessionID)
	if existing != nil && (existing.active() != "" || existing.compacting()) {
		return nil, invalidParams("session has an active run")
	}

	if err := s.service.ReloadProviders(ctx); err != nil {
		return nil, internalError(err)
	}

	detail, err := s.service.GetThread(ctx, params.SessionID)
	if err != nil {
		return nil, mapAppError(err, params.SessionID)
	}
	thread := detail.Thread
	cwd, rpcErr := resumeCwd(params.Cwd, thread.Cwd)
	if rpcErr != nil {
		return nil, rpcErr
	}
	dirs := append([]string(nil), thread.AdditionalDirs...)
	dirsProvided := params.AdditionalDirectories != nil
	if dirsProvided {
		validated, rpcErr := validateAdditionalDirectories(*params.AdditionalDirectories)
		if rpcErr != nil {
			return nil, rpcErr
		}
		dirs = validated
	}

	// Prepare everything that can fail before tearing down the working
	// session, so an invalid request never leaves the client with an unknown
	// session.
	configs, rpcErr := parseMCPServers(params.MCPServers)
	if rpcErr != nil {
		return nil, rpcErr
	}
	for index := range configs {
		if configs[index].Command != "" {
			configs[index].Dir = cwd
		}
	}
	mcpSession, statuses, mcpErr := connectSessionMCP(ctx, configs, s.mcpElicitationHandler(thread.ID), s.mcpElicitationModes())
	if mcpErr != nil {
		_ = mcpSession.close()
		s.logger.Printf("session/resume: mcp configuration: %v", mcpErr)
		return nil, invalidParams("mcpServers: invalid configuration")
	}

	if dirsProvided && !stringSlicesEqual(thread.AdditionalDirs, dirs) {
		updated, err := s.service.UpdateThread(ctx, thread.ID, app.UpdateThreadInput{
			AdditionalDirs: &dirs,
		})
		if err != nil {
			_ = mcpSession.close()
			return nil, mapAppError(err, params.SessionID)
		}
		thread = updated
	}

	sess := newSession(thread, mcpSession)
	if err := s.prepareSession(sess); err != nil {
		_ = mcpSession.close()
		return nil, internalError(err)
	}
	sess.tasks.rehydrate(detail.Messages)

	if existing != nil {
		s.detachSession(params.SessionID)
		s.stopSession(ctx, existing)
	}

	s.registerSession(sess)
	s.logMCPStatuses("session/resume", statuses)
	if mcpSession != nil && mcpSession.toolsErr != nil {
		s.logger.Printf("session/resume: MCP tools unavailable: %v", mcpSession.toolsErr)
	}

	if replay {
		s.replayTranscript(ctx, sess, detail.Messages)
	}
	s.notifyIdleSnapshot(sess.id)
	s.emitMCPNotices(sess.id, statuses)
	return map[string]any{
		"configOptions":     s.configOptions(thread),
		"availableCommands": s.announceAvailableCommands(sess),
	}, nil
}

// forkSession clones a persisted thread and its messages into a new session.
// The fork connects the request's MCP servers and is ready for prompts.
func (s *Server) forkSession(ctx context.Context, raw json.RawMessage) (any, *rpcError) {
	var params forkSessionParams
	if rpcErr := decodeParams(raw, &params); rpcErr != nil {
		return nil, rpcErr
	}
	if strings.TrimSpace(params.SessionID) == "" {
		return nil, invalidParams("sessionId is required")
	}
	if rpcErr := s.rejectIfChildSession(ctx, params.SessionID); rpcErr != nil {
		return nil, rpcErr
	}

	if err := s.service.ReloadProviders(ctx); err != nil {
		return nil, internalError(err)
	}

	source, err := s.service.GetThread(ctx, params.SessionID)
	if err != nil {
		return nil, mapAppError(err, params.SessionID)
	}
	cwd := source.Thread.Cwd
	if strings.TrimSpace(params.Cwd) != "" {
		validated, rpcErr := validateCwd(params.Cwd)
		if rpcErr != nil {
			return nil, rpcErr
		}
		cwd = validated
	}
	dirs := append([]string(nil), source.Thread.AdditionalDirs...)
	dirsProvided := params.AdditionalDirectories != nil
	if dirsProvided {
		validated, rpcErr := validateAdditionalDirectories(*params.AdditionalDirectories)
		if rpcErr != nil {
			return nil, rpcErr
		}
		dirs = validated
	}

	configs, rpcErr := parseMCPServers(params.MCPServers)
	if rpcErr != nil {
		return nil, rpcErr
	}
	for index := range configs {
		if configs[index].Command != "" {
			configs[index].Dir = cwd
		}
	}
	clone, err := s.service.ForkThread(ctx, source.Thread.ID)
	if err != nil {
		return nil, mapAppError(err, params.SessionID)
	}
	mcpSession, statuses, mcpErr := connectSessionMCP(ctx, configs, s.mcpElicitationHandler(clone.ID), s.mcpElicitationModes())
	if mcpErr != nil {
		_ = mcpSession.close()
		s.rollbackForkedThread(ctx, clone.ID)
		s.logger.Printf("session/fork: mcp configuration: %v", mcpErr)
		return nil, invalidParams("mcpServers: invalid configuration")
	}
	update := app.UpdateThreadInput{Cwd: &cwd}
	if dirsProvided {
		// The clone already carries the source roots when the client omits
		// additionalDirectories.
		update.AdditionalDirs = &dirs
	}
	updated, err := s.service.UpdateThread(ctx, clone.ID, update)
	if err != nil {
		_ = mcpSession.close()
		s.rollbackForkedThread(ctx, clone.ID)
		return nil, mapAppError(err, clone.ID)
	}

	clonedDetail, err := s.service.GetThread(ctx, updated.ID)
	if err != nil {
		_ = mcpSession.close()
		s.rollbackForkedThread(ctx, updated.ID)
		return nil, mapAppError(err, updated.ID)
	}

	sess := newSession(updated, mcpSession)
	if err := s.prepareSession(sess); err != nil {
		_ = mcpSession.close()
		s.rollbackForkedThread(ctx, updated.ID)
		return nil, internalError(err)
	}
	sess.tasks.rehydrate(clonedDetail.Messages)
	s.registerSession(sess)
	s.logMCPStatuses("session/fork", statuses)
	if mcpSession != nil && mcpSession.toolsErr != nil {
		s.logger.Printf("session/fork: MCP tools unavailable: %v", mcpSession.toolsErr)
	}

	return map[string]any{
		"sessionId":     updated.ID,
		"configOptions": s.configOptions(updated),
	}, nil
}

func (s *Server) rollbackForkedThread(ctx context.Context, threadID string) {
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := s.service.DeleteThread(cleanupCtx, threadID); err != nil {
		s.logger.Printf("session/fork: rollback thread %s: %v", threadID, err)
	}
}

// deleteSession releases any active runtime state, then removes the persisted
// thread and its messages. Unknown IDs are rejected as protocol errors.
func (s *Server) deleteSession(ctx context.Context, raw json.RawMessage) (any, *rpcError) {
	var params sessionIDParams
	if rpcErr := decodeParams(raw, &params); rpcErr != nil {
		return nil, rpcErr
	}
	if strings.TrimSpace(params.SessionID) == "" {
		return nil, invalidParams("sessionId is required")
	}
	if rpcErr := s.rejectIfChildSession(ctx, params.SessionID); rpcErr != nil {
		return nil, rpcErr
	}

	if sess, ok := s.detachSession(params.SessionID); ok {
		s.stopSession(ctx, sess)
	}
	if err := s.service.DeleteThread(ctx, params.SessionID); err != nil {
		return nil, mapAppError(err, params.SessionID)
	}
	return map[string]any{}, nil
}

// closeSession ends the session on this connection and releases its runtime
// resources. Persisted history stays available for a later resume.
func (s *Server) closeSession(ctx context.Context, raw json.RawMessage) (any, *rpcError) {
	var params sessionIDParams
	if rpcErr := decodeParams(raw, &params); rpcErr != nil {
		return nil, rpcErr
	}
	if strings.TrimSpace(params.SessionID) == "" {
		return nil, invalidParams("sessionId is required")
	}
	if rpcErr := s.rejectIfChildSession(ctx, params.SessionID); rpcErr != nil {
		return nil, rpcErr
	}

	if sess, ok := s.detachSession(params.SessionID); ok {
		s.stopSession(ctx, sess)
	}
	return map[string]any{}, nil
}

// stopSession cancels any active run, waits for its final updates, closes MCP
// clients, and releases the workspace tool set when no run still needs it.
func (s *Server) stopSession(ctx context.Context, sess *session) {
	if runID := sess.active(); runID != "" {
		sess.markRunCanceled(runID)
		if err := s.service.CancelRun(runID); err != nil &&
			!errors.Is(err, app.ErrRunNotFound) && !errors.Is(err, app.ErrRunFinished) {
			s.logger.Printf("session %s: cancel run: %v", sess.id, err)
		}
		waitCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		if !sess.waitIdle(waitCtx) {
			s.logger.Printf("session %s: active run did not stop before close", sess.id)
		}
		cancel()
	}
	if sess.cancelCompaction() {
		if done := sess.compactionFinished(); done != nil {
			waitCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			select {
			case <-done:
			case <-waitCtx.Done():
				s.logger.Printf("session %s: compaction did not stop before close", sess.id)
			}
			cancel()
		}
	}
	if err := sess.closeMCP(); err != nil {
		s.logger.Printf("session %s: close MCP: %v", sess.id, err)
	}
	sess.closeSubagents(ctx, s)

	var dirs []string
	if len(sess.roots) > 1 {
		dirs = append(dirs, sess.roots[1:]...)
	}
	// Stop this session's own background terminals before removing ownership so
	// they do not stay orphaned when another session keeps the shared workspace
	// process manager alive.
	for _, termID := range s.sessionTerminals(sess.id) {
		_ = s.service.CancelProcess(sess.cwd, dirs, termID)
	}
	s.unregisterSessionTerminals(sess.id)

	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if err := s.service.ReleaseWorkspace(cleanupCtx, sess.cwd, dirs); err != nil &&
		!errors.Is(err, app.ErrClosed) {
		s.logger.Printf("session %s: release workspace: %v", sess.id, err)
	}
}

func (s *Server) registerSession(sess *session) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sessions[sess.id] = sess
}

func (s *Server) lookupSession(id string) *session {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sessions[id]
}

// detachSession removes a session from the connection map and reports whether
// it existed. Removing first prevents new prompts from racing with cleanup.
func (s *Server) detachSession(id string) (*session, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sess := s.sessions[id]
	if sess == nil {
		return nil, false
	}
	delete(s.sessions, id)
	return sess, true
}

// resumeCwd validates the resume cwd against the persisted thread. Clients must
// send the session's working directory; an omitted value keeps the stored one.
func resumeCwd(requested, stored string) (string, *rpcError) {
	requested = strings.TrimSpace(requested)
	if requested == "" {
		return stored, nil
	}
	if !filepath.IsAbs(requested) {
		return "", invalidParams("cwd must be an absolute path")
	}
	requested = filepath.Clean(requested)
	if requested != filepath.Clean(stored) {
		return "", invalidParams("cwd does not match the session working directory")
	}
	return requested, nil
}

func decodeOptionalParams(raw json.RawMessage, target any) *rpcError {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	return decodeParams(raw, target)
}

func encodeThreadCursor(cursor *app.ThreadCursor) string {
	payload, err := json.Marshal(cursor)
	if err != nil {
		return ""
	}
	return base64.RawURLEncoding.EncodeToString(payload)
}

func decodeThreadCursor(token string) (*app.ThreadCursor, *rpcError) {
	payload, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil {
		return nil, invalidParams("cursor is invalid")
	}
	var cursor app.ThreadCursor
	if err := json.Unmarshal(payload, &cursor); err != nil {
		return nil, invalidParams("cursor is invalid")
	}
	if cursor.ID == "" || cursor.UpdatedAt.IsZero() {
		return nil, invalidParams("cursor is invalid")
	}
	return &cursor, nil
}

func stringSlicesEqual(left, right []string) bool {
	if len(left) != len(right) {
		return false
	}
	for index := range left {
		if left[index] != right[index] {
			return false
		}
	}
	return true
}
