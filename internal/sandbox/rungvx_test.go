package sandbox

import (
	"context"
	"errors"
	"testing"
)

func TestLocalStartRejectsCanceledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	l := &Launcher{opts: Options{RungvxPath: t.TempDir() + "/missing"}}
	if h, err := l.Start(ctx, "runner", "jit"); h != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("Start = (%v, %v), want (nil, context.Canceled)", h, err)
	}
}
