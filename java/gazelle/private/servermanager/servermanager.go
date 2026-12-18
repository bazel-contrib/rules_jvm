package servermanager

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	pb "github.com/bazel-contrib/rules_jvm/java/gazelle/private/javaparser/proto/gazelle/java/javaparser/v0"
	"google.golang.org/grpc"
)

type ServerManager struct {
	workspace    string
	javaLogLevel string
	cpus         int
	tmpdir       string

	mu   sync.Mutex
	conn *grpc.ClientConn
}

type JavaparserLocator interface {
	locateJavaparser(jvmFlags []string) (string, error)
	startupFlags(jvmFlags []string) []string
}

func New(workspace, javaLogLevel string, cpus int) (*ServerManager, error) {
	dir, err := os.MkdirTemp(os.Getenv("TMPDIR"), "gazelle-javaparser")
	if err != nil {
		return nil, fmt.Errorf("failed to create tmpdir to start javaparser server: %w", err)
	}
	return &ServerManager{
		workspace:    workspace,
		javaLogLevel: javaLogLevel,
		cpus:         cpus,
		tmpdir:       dir,
	}, nil
}

func (m *ServerManager) Connect() (*grpc.ClientConn, error) {
	return m.connect(m)
}

func (m *ServerManager) connect(locator JavaparserLocator) (conn *grpc.ClientConn, retErr error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.conn != nil {
		return m.conn, nil
	}

	var cmd *exec.Cmd
	defer func() {
		if retErr != nil {
			cleanupFailedConnect(cmd, m.tmpdir)
		}
	}()
	logLevelFlag := fmt.Sprintf("-Dorg.slf4j.simpleLogger.defaultLogLevel=%s", m.javaLogLevel)

	jvmFlags := []string{
		logLevelFlag,
		fmt.Sprintf("-XX:ActiveProcessorCount=%d", m.cpus),
	}

	portFilePath := filepath.Join(m.tmpdir, "port")

	javaParserPath, err := locator.locateJavaparser(jvmFlags)
	if err != nil {
		return nil, fmt.Errorf("failed to find javaparser: %w", err)
	}

	commandArgs := []string{javaParserPath}
	commandArgs = append(commandArgs, locator.startupFlags(jvmFlags)...)
	commandArgs = append(commandArgs,
		"--server-port-file-path", portFilePath,
		"--workspace", m.workspace,
		"--idle-timeout", "30",
	)

	cmd = exec.Command(commandArgs[0], commandArgs[1:]...)

	// Send JavaParser stdout to stderr for two reasons:
	//  1. We don't want to pollute our own stdout
	//  2. Java does some output buffer sniffing where it will block its own progress until the
	//     stdout buffer is read from, whereas stderr is unbuffered so doesn't hit this issue.
	cmd.Stdout = os.Stderr
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("failed to start javaparser sever: %w", err)
	}

	port, err := readPort(portFilePath)
	if err != nil {
		return nil, fmt.Errorf("failed to read port from javaparser server - maybe it crashed: %w", err)
	}

	addr := fmt.Sprintf("localhost:%d", port)

	conn, err = grpc.DialContext(context.Background(), addr, grpc.WithInsecure(), grpc.WithBlock())
	if err != nil {
		return nil, fmt.Errorf("failed to connect to javaparser server: %w", err)
	}

	m.conn = conn

	return conn, nil
}

func cleanupFailedConnect(cmd *exec.Cmd, tmpdir string) {
	if cmd != nil && cmd.Process != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	}
	_ = os.RemoveAll(tmpdir)
}

const (
	winErrAccessDenied     = syscall.Errno(5)
	winErrSharingViolation = syscall.Errno(32)
	winErrLockViolation    = syscall.Errno(33)
)

type portReader struct {
	timeout      time.Duration
	pollInterval time.Duration
	readFile     func(string) ([]byte, error)
	goos         string
}

func readPort(path string) (int32, error) {
	return portReader{
		timeout:      10 * time.Second,
		pollInterval: 10 * time.Millisecond,
		readFile:     os.ReadFile,
		goos:         runtime.GOOS,
	}.read(path)
}

func (r portReader) read(path string) (int32, error) {
	deadline := time.Now().Add(r.timeout)
	for {
		bs, err := r.readFile(path)
		if err != nil {
			if !isRetryablePortReadErr(err, r.goos) {
				return 0, err
			}
			if time.Now().After(deadline) {
				return 0, fmt.Errorf("timed out waiting for port file to be written by javaparser server: %w", err)
			}
			time.Sleep(r.pollInterval)
			continue
		}

		portStr := strings.TrimSpace(string(bs))
		if portStr == "" {
			if time.Now().After(deadline) {
				return 0, fmt.Errorf("timed out waiting for port file to be written by javaparser server: port file %q is empty", path)
			}
			time.Sleep(r.pollInterval)
			continue
		}

		port, err := strconv.ParseInt(portStr, 10, 32)
		if err != nil {
			return 0, fmt.Errorf("error parsing port (%q) written by javaparser server: %w", portStr, err)
		}
		return int32(port), nil
	}
}

func isRetryablePortReadErr(err error, goos string) bool {
	if errors.Is(err, os.ErrNotExist) {
		return true
	}
	if goos != "windows" {
		return false
	}
	var errno syscall.Errno
	if errors.As(err, &errno) {
		return errno == winErrAccessDenied || errno == winErrSharingViolation || errno == winErrLockViolation
	}
	return false
}

func (m *ServerManager) Shutdown() {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.conn != nil {
		cc := pb.NewLifecycleClient(m.conn)

		// Ask the server to shut down, but don't block indefinitely.
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_, _ = cc.Shutdown(ctx, &pb.ShutdownRequest{})

		// Give the server a brief moment to send GOAWAY and close cleanly to avoid DEBUG stacktraces.
		time.Sleep(100 * time.Millisecond)

		m.conn.Close()
		m.conn = nil
	}

	_ = os.RemoveAll(m.tmpdir)
}
