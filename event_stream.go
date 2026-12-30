package einoai

import (
	"context"
	"errors"
	"io"
	"sync"
	"time"
)

const eventStreamBlockDuration = 250 * time.Millisecond

type redisEventStream struct {
	store     *redisStore
	sessionID string
	runID     string
	lastID    string
	pending   []*RunEvent
	terminal  bool

	closeMu     sync.Mutex
	closed      bool
	closeCtx    context.Context
	closeCancel context.CancelFunc
}

func newRedisEventStream(store *redisStore, sessionID, runID, afterEventID string) *redisEventStream {
	if afterEventID == "" {
		afterEventID = "0-0"
	}
	closeCtx, closeCancel := context.WithCancel(context.Background())
	return &redisEventStream{
		store:       store,
		sessionID:   sessionID,
		runID:       runID,
		lastID:      afterEventID,
		closeCtx:    closeCtx,
		closeCancel: closeCancel,
	}
}

func (s *redisEventStream) Next(ctx context.Context) (*RunEvent, error) {
	readCtx, cancel, ok := s.readContext(ctx)
	if !ok {
		return nil, io.EOF
	}
	defer cancel()

	for {
		if err := readCtx.Err(); err != nil {
			if s.isClosed() {
				return nil, io.EOF
			}
			return nil, err
		}

		if len(s.pending) > 0 {
			ev := s.pending[0]
			s.pending = s.pending[1:]
			s.lastID = ev.ID
			return ev, nil
		}

		// go-redis cannot interrupt an in-flight blocking socket read from a
		// cancellation-only context. Keep BLOCK bounded so Close is observed
		// promptly without leaking a reader goroutine or dedicated connection.
		block := eventStreamBlockDuration
		if s.terminal {
			block = -1
		}
		events, err := s.store.readAfter(readCtx, s.sessionID, s.runID, s.lastID, block, 64)
		if err != nil {
			if s.isClosed() && errors.Is(err, context.Canceled) {
				return nil, io.EOF
			}
			return nil, err
		}
		if len(events) > 0 {
			s.pending = events
			continue
		}
		if s.terminal {
			return nil, io.EOF
		}

		run, err := s.store.getRun(readCtx, s.sessionID, s.runID)
		if err != nil {
			if s.isClosed() && errors.Is(err, context.Canceled) {
				return nil, io.EOF
			}
			return nil, err
		}
		if run == nil {
			// A live subscriber lost the run (for example, StopRun atomically
			// removed both keys). This is not an ordinary completed stream.
			return nil, ErrRunNotFound
		}
		// The terminal XADD can race with the preceding XREAD timeout. Do
		// one final non-blocking drain after observing the terminal status.
		s.terminal = isTerminalRunStatus(run.Status)
	}
}

func (s *redisEventStream) Close() error {
	s.closeMu.Lock()
	defer s.closeMu.Unlock()
	if s.closed {
		return nil
	}
	s.ensureCloseContextLocked()
	s.closed = true
	s.closeCancel()
	return nil
}

func (s *redisEventStream) readContext(ctx context.Context) (context.Context, context.CancelFunc, bool) {
	if ctx == nil {
		ctx = context.Background()
	}

	s.closeMu.Lock()
	if s.closed {
		s.closeMu.Unlock()
		return nil, nil, false
	}
	s.ensureCloseContextLocked()
	closeCtx := s.closeCtx
	s.closeMu.Unlock()

	readCtx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(closeCtx, cancel)
	return readCtx, func() {
		stop()
		cancel()
	}, true
}

func (s *redisEventStream) ensureCloseContextLocked() {
	if s.closeCtx != nil {
		return
	}
	s.closeCtx, s.closeCancel = context.WithCancel(context.Background())
}

func (s *redisEventStream) isClosed() bool {
	s.closeMu.Lock()
	defer s.closeMu.Unlock()
	return s.closed
}
