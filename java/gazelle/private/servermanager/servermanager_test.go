package servermanager

import (
	"errors"
	"os"
	"strings"
	"testing"
	"time"
)

func TestShutdownRemovesTemporaryDirectoryWithoutConnection(t *testing.T) {
	tmpRoot := t.TempDir()
	t.Setenv("TMPDIR", tmpRoot)

	manager, err := New("workspace", "info", 1)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(manager.tmpdir) })
	if _, err := os.Stat(manager.tmpdir); err != nil {
		t.Fatalf("temporary directory was not created: %v", err)
	}

	manager.Shutdown()

	if _, err := os.Stat(manager.tmpdir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("temporary directory still exists after shutdown: %v", err)
	}
}

func TestConnectFailureRemovesTemporaryDirectory(t *testing.T) {
	tmpRoot := t.TempDir()
	t.Setenv("TMPDIR", tmpRoot)

	manager, err := New("workspace", "info", 1)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(manager.tmpdir) })

	_, err = manager.connect(failingJavaparserLocator{})
	if err == nil {
		t.Fatal("Connect succeeded; want locator failure")
	}
	if _, err := os.Stat(manager.tmpdir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("temporary directory still exists after failed connect: %v", err)
	}
}

type failingJavaparserLocator struct{}

func (failingJavaparserLocator) locateJavaparser([]string) (string, error) {
	return "", errors.New("test locator failure")
}

func (failingJavaparserLocator) startupFlags([]string) []string {
	return nil
}

func TestReadPortRetriesWindowsSharingViolations(t *testing.T) {
	responses := []struct {
		data []byte
		err  error
	}{
		{err: &os.PathError{Op: "open", Path: "port", Err: os.ErrNotExist}},
		{err: &os.PathError{Op: "open", Path: "port", Err: winErrSharingViolation}},
		{err: &os.PathError{Op: "open", Path: "port", Err: winErrLockViolation}},
		{err: &os.PathError{Op: "open", Path: "port", Err: winErrAccessDenied}},
		{data: []byte("")},
		{data: []byte("12345\n")},
	}
	attempts := 0
	reader := portReader{
		timeout:      time.Second,
		pollInterval: time.Millisecond,
		goos:         "windows",
		readFile: func(string) ([]byte, error) {
			resp := responses[attempts]
			attempts++
			return resp.data, resp.err
		},
	}

	port, err := reader.read("port")
	if err != nil {
		t.Fatalf("read returned unexpected error: %v", err)
	}
	if port != 12345 {
		t.Fatalf("read returned port %d, want 12345", port)
	}
	if attempts != len(responses) {
		t.Fatalf("read made %d attempts, want %d", attempts, len(responses))
	}
}

func TestReadPortDoesNotRetryWindowsErrnoOnNonWindows(t *testing.T) {
	sharingErr := &os.PathError{Op: "open", Path: "port", Err: winErrSharingViolation}
	attempts := 0
	reader := portReader{
		timeout:      time.Second,
		pollInterval: time.Millisecond,
		goos:         "linux",
		readFile: func(string) ([]byte, error) {
			attempts++
			return nil, sharingErr
		},
	}

	_, err := reader.read("port")
	if !errors.Is(err, winErrSharingViolation) {
		t.Fatalf("read error = %v, want %v", err, winErrSharingViolation)
	}
	if attempts != 1 {
		t.Fatalf("read made %d attempts, want 1", attempts)
	}
}

func TestReadPortReportsLastRetryableErrorOnTimeout(t *testing.T) {
	reader := portReader{
		timeout:      5 * time.Millisecond,
		pollInterval: time.Millisecond,
		goos:         "windows",
		readFile: func(path string) ([]byte, error) {
			return nil, &os.PathError{Op: "open", Path: path, Err: winErrSharingViolation}
		},
	}

	_, err := reader.read("port")
	if err == nil {
		t.Fatal("read unexpectedly succeeded")
	}
	if !errors.Is(err, winErrSharingViolation) {
		t.Fatalf("timeout error %v does not wrap %v", err, winErrSharingViolation)
	}
	if !strings.Contains(err.Error(), "timed out waiting for port file") {
		t.Fatalf("timeout error %q missing timeout message", err.Error())
	}
}

func TestReadPortFailsImmediatelyOnInvalidPort(t *testing.T) {
	attempts := 0
	reader := portReader{
		timeout:      time.Second,
		pollInterval: time.Millisecond,
		goos:         "windows",
		readFile: func(string) ([]byte, error) {
			attempts++
			return []byte("not-a-port"), nil
		},
	}

	_, err := reader.read("port")
	if err == nil || !strings.Contains(err.Error(), "error parsing port") {
		t.Fatalf("read error = %v, want parse error", err)
	}
	if attempts != 1 {
		t.Fatalf("read made %d attempts, want 1", attempts)
	}
}
