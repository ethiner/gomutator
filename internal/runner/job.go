package runner

import "context"

// job is one piece of work that runs in another goroutine. The function that started it must call
// stop before it returns.
type job[T any] struct {
	cancel context.CancelFunc
	done   chan struct{}
	v      T
	err    error
}

func start[T any](ctx context.Context, f func(context.Context) (T, error)) *job[T] {
	ctx, cancel := context.WithCancel(ctx)
	j := &job[T]{cancel: cancel, done: make(chan struct{})}
	go func() {
		defer close(j.done)
		j.v, j.err = f(ctx)
	}()
	return j
}

// wait waits for the work to finish and returns its result.
func (j *job[T]) wait() (T, error) {
	<-j.done
	return j.v, j.err
}

// stop cancels the work and waits for it to finish. It may be called after the work has finished.
func (j *job[T]) stop() {
	j.cancel()
	<-j.done
}
