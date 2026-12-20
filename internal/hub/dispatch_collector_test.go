package hub_test

import (
	"testing"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

// dispatchCollector buffers all AttemptDispatchFrames from env.dispatches without ever
// dropping frames destined for sibling/reviewer/downstream tasks.
type dispatchCollector struct {
	env *busHubTestEnv
	buf []protocol.AttemptDispatchFrame
}

func newDispatchCollector(env *busHubTestEnv) *dispatchCollector {
	return &dispatchCollector{env: env}
}

func (c *dispatchCollector) waitFor(t *testing.T, timeout time.Duration, pred func(protocol.AttemptDispatchFrame) bool, desc string) protocol.AttemptDispatchFrame {
	t.Helper()
	for i, df := range c.buf {
		if pred(df) {
			c.buf = append(c.buf[:i], c.buf[i+1:]...)
			return df
		}
	}
	deadline := time.After(timeout)
	for {
		select {
		case df := <-c.env.dispatches:
			if pred(df) {
				return df
			}
			c.buf = append(c.buf, df)
		case <-deadline:
			t.Fatalf("timed out waiting for dispatch (%s); buffered=%d", desc, len(c.buf))
			return protocol.AttemptDispatchFrame{}
		}
	}
}

func (c *dispatchCollector) waitTask(t *testing.T, taskID string, timeout time.Duration) protocol.AttemptDispatchFrame {
	return c.waitFor(t, timeout, func(df protocol.AttemptDispatchFrame) bool {
		return df.TaskID == taskID
	}, "task="+taskID)
}

func (c *dispatchCollector) assertNoTask(t *testing.T, taskID string, wait time.Duration) {
	t.Helper()
	for _, df := range c.buf {
		if df.TaskID == taskID {
			t.Fatalf("unexpected buffered dispatch on task %s (attempt=%s prompt=%q)", taskID, df.AttemptID, df.Prompt)
		}
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	for {
		select {
		case df := <-c.env.dispatches:
			if df.TaskID == taskID {
				t.Fatalf("unexpected dispatch on task %s (attempt=%s prompt=%q)", taskID, df.AttemptID, df.Prompt)
			}
			c.buf = append(c.buf, df)
		case <-timer.C:
			return
		}
	}
}
