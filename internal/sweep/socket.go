// Package sweep implements the level-triggered pull-request sweep engine,
// wire-bounded bellhop.external.v1 snapshot projection, and AF_UNIX transport.
package sweep

import (
	"context"
	"fmt"
	"io"
	"net"
	"path/filepath"
	"time"

	"github.com/HMetcalfeW/doorman/internal/config"
	"github.com/HMetcalfeW/doorman/internal/externalwire"
)

const (
	// SourceName is the canonical bellhop.external.v1 source name for doorman.
	SourceName = "doorman"
	// DefaultSocketTimeout bounds one external.sock connect, write, and ACK round-trip.
	DefaultSocketTimeout = 2 * time.Second
)

// ExternalSender transmits one encoded bellhop.external.v1 snapshot frame and
// validates the returned ACK line.
type ExternalSender interface {
	SendSnapshot(ctx context.Context, socketPath string, encodedFrame []byte) (externalwire.Ack, error)
}

// DefaultBellhopSocketPath returns <homeDir>/Library/Application Support/Bellhop/external.sock.
func DefaultBellhopSocketPath(homeDir string) string {
	return filepath.Join(filepath.Clean(homeDir), "Library", "Application Support", "Bellhop", "external.sock")
}

// ResolveSocketPath returns notify.external_socket when configured, or the
// default Bellhop external.sock path under homeDir.
func ResolveSocketPath(homeDir string, userCfg config.UserConfig) string {
	if userCfg.Notify.ExternalSocket != "" {
		return userCfg.Notify.ExternalSocket
	}
	return DefaultBellhopSocketPath(homeDir)
}

// SocketSender delivers EOF-delimited bellhop.external.v1 frames over AF_UNIX.
type SocketSender struct {
	Timeout time.Duration
}

// NewSocketSender constructs a SocketSender with DefaultSocketTimeout.
func NewSocketSender() *SocketSender {
	return &SocketSender{Timeout: DefaultSocketTimeout}
}

// SendSnapshot connects to socketPath, writes encodedFrame, half-closes the
// write direction with shutdown(SHUT_WR), and reads one bounded ACK line.
func (s *SocketSender) SendSnapshot(ctx context.Context, socketPath string, encodedFrame []byte) (externalwire.Ack, error) {
	if len(encodedFrame) > externalwire.MaxFrameBytes {
		return externalwire.Ack{}, externalwire.ErrOversize
	}
	timeout := s.Timeout
	if timeout <= 0 {
		timeout = DefaultSocketTimeout
	}

	deadline := time.Now().Add(timeout)
	if ctxDeadline, has := ctx.Deadline(); has && ctxDeadline.Before(deadline) {
		deadline = ctxDeadline
	}

	dialer := net.Dialer{Deadline: deadline}
	conn, err := dialer.DialContext(ctx, "unix", socketPath)
	if err != nil {
		return externalwire.Ack{}, err
	}
	defer conn.Close()

	unixConn, ok := conn.(*net.UnixConn)
	if !ok {
		return externalwire.Ack{}, fmt.Errorf("unexpected connection type for unix socket")
	}

	if err := unixConn.SetDeadline(deadline); err != nil {
		return externalwire.Ack{}, err
	}
	stopCancel := context.AfterFunc(ctx, func() {
		_ = unixConn.SetDeadline(time.Unix(1, 0))
	})
	defer stopCancel()

	if err := writeFull(unixConn, encodedFrame); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return externalwire.Ack{}, ctxErr
		}
		return externalwire.Ack{}, fmt.Errorf("write snapshot frame: %w", err)
	}
	if err := unixConn.CloseWrite(); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return externalwire.Ack{}, ctxErr
		}
		return externalwire.Ack{}, fmt.Errorf("half-close snapshot socket: %w", err)
	}

	raw, err := io.ReadAll(io.LimitReader(unixConn, externalwire.MaxAckBytes+1))
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return externalwire.Ack{}, ctxErr
		}
		return externalwire.Ack{}, fmt.Errorf("read bellhop ack: %w", err)
	}
	ack, err := externalwire.DecodeAckLine(raw)
	if err != nil {
		return externalwire.Ack{}, fmt.Errorf("decode bellhop ack: %w", err)
	}
	switch ack.Kind {
	case externalwire.AckSnapshotOK:
		return ack, nil
	case externalwire.AckRejected:
		return ack, fmt.Errorf("bellhop rejected snapshot: %s", ack.Error)
	default:
		return ack, fmt.Errorf("bellhop returned unexpected ack kind %d", ack.Kind)
	}
}

func writeFull(w io.Writer, data []byte) error {
	for len(data) > 0 {
		n, err := w.Write(data)
		if err != nil {
			return err
		}
		data = data[n:]
	}
	return nil
}
