//go:build windows

package install

import (
	"context"
	"time"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows/svc/mgr"
)

// openServiceFor opens a native service with the given access, connecting to the SCM
// with connect rights only (enough for an account the service's SDDL lets control it).
func openServiceFor(name string, access uint32) (*mgr.Service, func(), error) {
	h, err := windows.OpenSCManager(nil, nil, windows.SC_MANAGER_CONNECT)
	if err != nil {
		return nil, nil, err
	}
	sh, err := windows.OpenService(h, windows.StringToUTF16Ptr(name), access)
	if err != nil {
		_ = windows.CloseServiceHandle(h)
		return nil, nil, err
	}
	s := &mgr.Service{Name: name, Handle: sh}
	return s, func() { _ = s.Close(); _ = windows.CloseServiceHandle(h) }, nil
}

func stopWindowsService(ctx context.Context, name string) error {
	s, done, err := openServiceFor(name, windows.SERVICE_STOP|windows.SERVICE_QUERY_STATUS)
	if err != nil {
		return err
	}
	defer done()
	return stopService(ctx, s, 30*time.Second)
}

func startWindowsService(ctx context.Context, name string) error {
	s, done, err := openServiceFor(name, windows.SERVICE_START|windows.SERVICE_QUERY_STATUS)
	if err != nil {
		return err
	}
	defer done()
	if err := s.Start(); err != nil {
		return err
	}
	return waitServiceState(ctx, s, svc.Running, 30*time.Second)
}

func windowsServicePID(name string) (int, bool) {
	s, done, err := openServiceFor(name, windows.SERVICE_QUERY_STATUS)
	if err != nil {
		return 0, false
	}
	defer done()
	q, err := s.Query()
	if err != nil {
		return 0, false
	}
	if q.State != svc.Running {
		return 0, true
	}
	return int(q.ProcessId), true
}
