package app

import "context"

// Store is the transcript persistence seam. Implementations must be safe for
// concurrent use by multiple runs and HTTP handlers.
type Store interface {
	CreateThread(ctx context.Context, thread *Thread) error
	GetThread(ctx context.Context, id string) (*Thread, error)
	ListThreads(ctx context.Context) ([]*Thread, error)
	ListThreadsFiltered(ctx context.Context, filter ThreadFilter) (*ThreadPage, error)
	UpdateThread(ctx context.Context, thread *Thread) error
	CloneThread(ctx context.Context, sourceID string, clone *Thread) error
	DeleteThread(ctx context.Context, id string) error

	AppendMessages(ctx context.Context, messages ...*Message) error
	// ReplaceMessages atomically replaces every message in a thread. On any
	// error the prior transcript is left untouched.
	ReplaceMessages(ctx context.Context, threadID string, messages ...*Message) error
	ListMessages(ctx context.Context, threadID string) ([]*Message, error)

	Close() error
}
