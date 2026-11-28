package main

import (
	"context"
	"time"

	"golang.org/x/sys/windows/svc"
)

// runAsService runs the controller under the Windows Service Control Manager when
// the SCM started this process. It reports false when the process runs from a console.
func runAsService(run func(ctx context.Context) error) (bool, error) {
	isService, err := svc.IsWindowsService()
	if err != nil || !isService {
		return false, err
	}
	h := &serviceHandler{run: run}
	// The name is ignored for a service that runs in its own process.
	if err := svc.Run("gvx-actions-runner", h); err != nil {
		return true, err
	}
	return true, h.err
}

type serviceHandler struct {
	run func(ctx context.Context) error
	err error
}

// stopWaitHint covers the time the controller needs to stop its sandboxes and
// deregister their runners.
const stopWaitHint = 90 * time.Second

func (h *serviceHandler) Execute(_ []string, req <-chan svc.ChangeRequest, status chan<- svc.Status) (bool, uint32) {
	const accepts = svc.AcceptStop | svc.AcceptShutdown | svc.AcceptPreShutdown
	status <- svc.Status{State: svc.StartPending}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- h.run(ctx) }()
	status <- svc.Status{State: svc.Running, Accepts: accepts}

	for {
		select {
		case err := <-done:
			// The controller stopped by itself: report a failure so the SCM
			// recovery actions restart it.
			h.err = err
			status <- svc.Status{State: svc.StopPending}
			if err != nil {
				return true, 1
			}
			return false, 0
		case r := <-req:
			switch r.Cmd {
			case svc.Interrogate:
				status <- r.CurrentStatus
			case svc.Stop, svc.Shutdown, svc.PreShutdown:
				status <- svc.Status{State: svc.StopPending, WaitHint: uint32(stopWaitHint / time.Millisecond)}
				cancel()
				h.err = <-done
				return false, 0
			}
		}
	}
}
