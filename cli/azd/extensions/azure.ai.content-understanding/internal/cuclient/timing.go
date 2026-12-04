// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package cuclient

import (
	"context"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore/runtime"
)

// Timing describes a CU request or a submission and its polling phase.
type Timing struct {
	Operation string
	Input     int
	Call      time.Duration
	Polling   time.Duration
	Polled    bool
}

type timingKey struct{}
type callClockKey struct{}

type timingScope struct {
	report    func(Timing)
	input     int
	operation *operationClock
}

// WithTiming registers a callback that may be invoked concurrently for different requests.
func WithTiming(ctx context.Context, report func(Timing)) context.Context {
	return context.WithValue(ctx, timingKey{}, timingScope{report: report})
}

// WithTimingInput identifies a batch item by its one-based input position.
func WithTimingInput(ctx context.Context, input int) context.Context {
	scope := getTiming(ctx)
	if scope.report == nil {
		return ctx
	}
	scope.input = input
	return context.WithValue(ctx, timingKey{}, scope)
}

func getTiming(ctx context.Context) timingScope {
	scope, _ := ctx.Value(timingKey{}).(timingScope)
	return scope
}

type callClock struct {
	scope timingScope
	start time.Time
}

func withCallClock(ctx context.Context) (context.Context, *callClock) {
	scope := getTiming(ctx)
	if scope.report == nil {
		return ctx, nil
	}
	call := &callClock{scope: scope}
	return context.WithValue(ctx, callClockKey{}, call), call
}

func recordDispatch(ctx context.Context) {
	if call, ok := ctx.Value(callClockKey{}).(*callClock); ok && call.start.IsZero() {
		call.start = time.Now()
	}
}

func (c *callClock) finish() {
	if c == nil || c.start.IsZero() {
		return
	}
	end := time.Now()
	if op := c.scope.operation; op != nil {
		if op.polling {
			op.lastPoll = end
		} else {
			op.submitted, op.call = end, end.Sub(c.start)
		}
		return
	}
	c.scope.report(Timing{Input: c.scope.input, Call: end.Sub(c.start)})
}

type operationClock struct {
	submitted time.Time
	lastPoll  time.Time
	call      time.Duration
	auth      time.Duration
	polling   bool
}

func pollOperation[T any](
	ctx context.Context, name string, interval time.Duration,
	begin func(context.Context) (*runtime.Poller[T], error),
) (T, error) {
	scope := getTiming(ctx)
	var poller *runtime.Poller[T]
	var clock *operationClock
	if scope.report != nil {
		clock = &operationClock{}
		scope.operation = clock
		ctx = context.WithValue(ctx, timingKey{}, scope)
		defer func() {
			if clock.submitted.IsZero() {
				return
			}
			timing := Timing{Input: scope.input, Operation: name, Call: clock.call, Polled: clock.polling}
			if clock.polling {
				end := clock.lastPoll
				if !poller.Done() || end.IsZero() {
					// Cancellation and failures can end polling before another request is sent.
					end = time.Now()
				}
				timing.Polling = max(0, end.Sub(clock.submitted)-clock.auth)
			}
			scope.report(timing)
		}()
	}
	poller, err := begin(ctx)
	if err != nil {
		var zero T
		return zero, err
	}
	if clock != nil {
		clock.polling = !poller.Done()
	}
	return poller.PollUntilDone(ctx, &runtime.PollUntilDoneOptions{Frequency: interval})
}
