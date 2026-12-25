//go:build !noquotas

package worker_test

import (
	"context"
	"fmt"

	"github.com/internetisalie/golua/worker"
)

func ExampleExecutor_Run() {
	exec, err := worker.New(worker.Config{})
	if err != nil {
		panic(err)
	}
	value, err := exec.Run(context.Background(), worker.Call{
		Name: "rank",
		Source: []byte(`return function(scores)
			local best = 1
			for i = 2, #scores do
				if scores[i] > scores[best] then best = i end
			end
			return best
		end`),
		Input: []any{int64(2), int64(7), int64(4)},
	})
	fmt.Println(value, err)
	// Output: 2 <nil>
}

func ExampleExecutor_Queue() {
	ctx := context.Background()
	exec, err := worker.New(worker.Config{})
	if err != nil {
		panic(err)
	}
	queue, err := exec.Queue(8)
	if err != nil {
		panic(err)
	}
	defer func() {
		queue.Close()
		_ = queue.Wait(ctx)
	}()
	job, err := queue.Submit(ctx, worker.Call{
		ID: "refresh", Source: []byte(`return function(x) return x + 1 end`), Input: int64(41),
	})
	if err != nil {
		panic(err)
	}
	// A UI host selects on Ready alongside its other events. Keep callbacks
	// on the owner, keyed by job. Until Next claims it, job.Cancel can win.
	<-queue.Ready()
	if out, ok := queue.Next(); ok && out.Job == job {
		fmt.Println(out.Job.ID(), out.Value, out.Err)
	}
	// Output: refresh 42 <nil>
}
