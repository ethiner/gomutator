package runner

import "context"

// job は、別のゴルーチンで動かす仕事 1 つです。始めた関数から戻る前に、必ず stop を呼びます。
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

// wait は、仕事が終わるのを待って結果を返します。
func (j *job[T]) wait() (T, error) {
	<-j.done
	return j.v, j.err
}

// stop は、仕事を取り消して終わるのを待ちます。終わったあとに呼んでもかまいません。
func (j *job[T]) stop() {
	j.cancel()
	<-j.done
}
