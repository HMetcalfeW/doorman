// Package cli implements the doorman command-line interface (status, wait,
// doctor, version, and help) with strict fail-closed argument validation.
package cli

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"path/filepath"
	"time"

	"github.com/HMetcalfeW/doorman/internal/externalwire"
)

const bellhopPingTimeout = 1 * time.Second

// DefaultBellhopSocketPath returns <homeDir>/Library/Application Support/Bellhop/external.sock.
func DefaultBellhopSocketPath(homeDir string) string {
	return filepath.Join(filepath.Clean(homeDir), "Library", "Application Support", "Bellhop", "external.sock")
}

// PingBellhopExternalSocket dials socketPath over AF_UNIX, sends a single
// EOF-delimited bellhop.external.v1 ping frame for source "doorman", and
// verifies a valid ok:true ACK line within 1 second.
func PingBellhopExternalSocket(ctx context.Context, socketPath string) error {
	dialer := net.Dialer{Timeout: bellhopPingTimeout}
	conn, err := dialer.DialContext(ctx, "unix", socketPath)
	if err != nil {
		return err
	}
	defer conn.Close()

	unixConn, ok := conn.(*net.UnixConn)
	if !ok {
		return fmt.Errorf("unexpected connection type for unix socket")
	}

	deadline := time.Now().Add(bellhopPingTimeout)
	if ctxDeadline, has := ctx.Deadline(); has && ctxDeadline.Before(deadline) {
		deadline = ctxDeadline
	}
	if err := unixConn.SetDeadline(deadline); err != nil {
		return err
	}

	frameBytes, err := externalwire.EncodeFrame(externalwire.Frame{
		Kind:   externalwire.FrameKindPing,
		Source: "doorman",
	})
	if err != nil {
		return err
	}
	if _, err := unixConn.Write(frameBytes); err != nil {
		return err
	}
	if err := unixConn.CloseWrite(); err != nil {
		return err
	}

	reader := bufio.NewReaderSize(io.LimitReader(unixConn, externalwire.MaxAckBytes+1), externalwire.MaxAckBytes+1)
	line, err := reader.ReadBytes('\n')
	if err != nil {
		return fmt.Errorf("read bellhop ping ack: %w", err)
	}
	ack, err := externalwire.DecodeAckLine(line)
	if err != nil {
		return fmt.Errorf("decode bellhop ping ack: %w", err)
	}
	switch ack.Kind {
	case externalwire.AckPingOK:
		return nil
	case externalwire.AckSnapshotOK:
		return fmt.Errorf("bellhop returned unexpected snapshot ack for ping (accepted=%d)", ack.Accepted)
	case externalwire.AckRejected:
		return fmt.Errorf("bellhop rejected ping: %s", ack.Error)
	default:
		return fmt.Errorf("bellhop returned unexpected ack kind %d for ping", ack.Kind)
	}
}
