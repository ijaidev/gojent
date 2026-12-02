package acp

import (
	"context"
	"errors"
	"strings"

	"github.com/ijaidev/gojent/codjent/internal/app"
)

// ACP defines the British spelling for this status and stop reason.
const compactionStatusCancelled = "cancelled" //nolint:misspell // ACP defines the British spelling.

// compactCommand recognizes an explicit /compact prompt and returns any
// preservation instructions that follow it.
func compactCommand(content string) (string, bool) {
	trimmed := strings.TrimSpace(content)
	switch {
	case trimmed == "/compact":
		return "", true
	case strings.HasPrefix(trimmed, "/compact "),
		strings.HasPrefix(trimmed, "/compact\n"),
		strings.HasPrefix(trimmed, "/compact\t"):
		return strings.TrimSpace(trimmed[len("/compact"):]), true
	default:
		return "", false
	}
}

// compact starts explicit context compaction and streams its progress. It
// returns as soon as the compaction is reserved so session/cancel can stop it.
func (s *Server) compact(ctx context.Context, sess *session, instructions string) (any, *rpcError) {
	compaction, err := s.service.StartCompaction(ctx, sess.id, instructions)
	if err != nil {
		return nil, mapAppError(err, sess.id)
	}

	done := make(chan struct{})
	sess.beginCompaction(compaction.Cancel, done)

	s.notify("session/update", map[string]any{
		"sessionId": sess.id,
		"update": map[string]any{
			"sessionUpdate": "state_update",
			"state":         "running",
		},
	})
	s.notifyCompaction(sess.id, compaction.ID, "in_progress", "", "")

	go func() {
		defer func() {
			sess.endCompaction(done)
			close(done)
		}()
		// Release only after the terminal updates below, so a pipelined prompt
		// cannot start before this compaction reports idle.
		defer compaction.Release()

		result, runErr := compaction.Run(func(chunk string) {
			s.notifyCompactionChunk(sess.id, compaction.ID, chunk)
		})
		switch {
		case runErr == nil && result != nil:
			s.notifyCompaction(sess.id, compaction.ID, "completed", result.Summary, "")
			s.notifyIdle(sess.id, "end_turn", "", nil)
		case runErr == nil:
			s.notifyCompaction(sess.id, compaction.ID, "failed", "", "compaction returned no result")
			s.notifyIdle(sess.id, "error", "compaction returned no result", nil)
		case errors.Is(runErr, app.ErrCompactionCanceled):
			s.notifyCompaction(sess.id, compaction.ID, compactionStatusCancelled, "", "compaction interrupted")
			s.notifyIdle(sess.id, compactionStatusCancelled, "", nil)
		default:
			message := runErr.Error()
			if message == "" {
				message = "compaction failed"
			}
			s.notifyCompaction(sess.id, compaction.ID, "failed", "", message)
			s.notifyIdle(sess.id, "error", message, nil)
		}
	}()

	return map[string]any{"messageId": compaction.ID}, nil
}

func (s *Server) notifyCompaction(sessionID, compactionID, status, summary, errMessage string) {
	update := map[string]any{
		"sessionUpdate": "compaction_update",
		"compactionId":  compactionID,
		"status":        status,
	}
	if summary != "" {
		update["summary"] = []map[string]any{{"type": "text", "text": summary}}
	}
	if errMessage != "" {
		update["error"] = errMessage
	}
	s.notify("session/update", map[string]any{
		"sessionId": sessionID,
		"update":    update,
	})
}

func (s *Server) notifyCompactionChunk(sessionID, compactionID, text string) {
	if text == "" {
		return
	}
	s.notify("session/update", map[string]any{
		"sessionId": sessionID,
		"update": map[string]any{
			"sessionUpdate": "compaction_summary_chunk",
			"compactionId":  compactionID,
			"content":       map[string]any{"type": "text", "text": text},
		},
	})
}
