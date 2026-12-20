package handler

import (
	"context"
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
)

// Redis remains authoritative. A local release wakes the oldest waiter;
// the timer covers HTTP/other-process releases and lost wakeups.
type wsAccountWaiters struct {
	mu     sync.Mutex
	queues map[int64][]chan struct{}
}

func (w *wsAccountWaiters) onRelease(id int64, release func()) func() {
	if release == nil {
		return nil
	}
	return func() {
		release()
		w.mu.Lock()
		defer w.mu.Unlock()
		for _, ch := range w.queues[id] {
			select {
			case ch <- struct{}{}:
				return
			default:
			}
		}
	}
}

func (w *wsAccountWaiters) enqueue(id int64) (<-chan struct{}, func()) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.queues == nil {
		w.queues = make(map[int64][]chan struct{})
	}
	wake := make(chan struct{}, 1)
	w.queues[id] = append(w.queues[id], wake)
	var once sync.Once
	return wake, func() {
		once.Do(func() {
			w.mu.Lock()
			defer w.mu.Unlock()
			q := w.queues[id]
			i := slices.Index(q, wake)
			if i < 0 {
				return
			}
			q = slices.Delete(q, i, i+1)
			if len(q) == 0 {
				delete(w.queues, id)
			} else {
				w.queues[id] = q
			}
		})
	}
}

func (h *OpenAIGatewayHandler) acquireWSAccountPair(
	ctx context.Context,
	account *service.Account,
	limit int,
	plan *service.AccountWaitPlan,
	userRelease *func(),
	tryUser func(context.Context) (func(), bool, error),
) (func(), bool, error) {
	if ctx.Err() != nil {
		return nil, false, nil
	}
	release, ok, err := h.concurrencyHelper.TryAcquireAccountSlot(ctx, account.ID, limit)
	if err != nil || ok {
		return release, ok, err
	}
	var timeout time.Duration
	var maxWaiting int
	if plan != nil {
		timeout, maxWaiting = plan.Timeout, plan.MaxWaiting
	} else if h.cfg != nil {
		timeout, maxWaiting = h.cfg.Gateway.Scheduling.StickySessionWaitTimeout, h.cfg.Gateway.Scheduling.StickySessionMaxWaiting
	}
	if timeout <= 0 || maxWaiting <= 0 {
		return nil, false, nil
	}
	if *userRelease != nil {
		(*userRelease)()
		*userRelease = nil
	}
	canWait, err := h.concurrencyHelper.IncrementAccountWaitCount(ctx, account.ID, maxWaiting)
	if err != nil || !canWait {
		return nil, false, err
	}
	defer h.concurrencyHelper.DecrementAccountWaitCount(ctx, account.ID)
	wake, leave := h.wsWaiters.enqueue(account.ID)
	defer leave()
	release, err = waitForWSSlot(ctx, "account", timeout, wake, func(waitCtx context.Context) (*service.AcquireResult, error) {
		slot, err := h.concurrencyHelper.concurrencyService.AcquireAccountSlot(waitCtx, account.ID, limit)
		if err != nil || !slot.Acquired {
			return slot, err
		}
		// Don't wait on a user queue while holding an account slot.
		u, acquired, err := tryUser(waitCtx)
		if err != nil || !acquired || waitCtx.Err() != nil {
			slot.ReleaseFunc()
			if u != nil {
				u()
			}
			if err == nil {
				err = waitCtx.Err()
			}
			return &service.AcquireResult{}, err
		}
		*userRelease = wrapReleaseOnDone(ctx, u)
		return slot, nil
	})
	if err != nil && *userRelease != nil {
		(*userRelease)()
		*userRelease = nil
	}
	var timeoutErr *ConcurrencyError
	if errors.As(err, &timeoutErr) || (err != nil && ctx.Err() != nil) {
		return nil, false, nil
	}
	return release, err == nil, err
}
