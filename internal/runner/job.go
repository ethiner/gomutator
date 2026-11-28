package runner

import "context"

// job は、別のゴルーチンで始めた仕事 1 つです。wait で結果を受け取り、stop で取り消して終わりを待ちます。
// 戻る前に必ず stop を呼び、go コマンドが終わるのを待ってから戻ります(Windows では、動いているプロセスが
// 一時ディレクトリの片付けを邪魔する)。取り消したときに待つのは go コマンド本体だけで、go が起こした
// コンパイラなどは待ちません。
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

// wait は、仕事が終わるのを待って結果を返します。何回呼んでもかまいません。
func (j *job[T]) wait() (T, error) {
	<-j.done
	return j.v, j.err
}

// stop は、仕事を取り消して終わるのを待ちます。終わったあとに呼んでもかまいません。
func (j *job[T]) stop() {
	j.cancel()
	<-j.done
}
