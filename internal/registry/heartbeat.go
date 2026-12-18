package registry

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"

	"github.com/HMetcalfeW/doorman/internal/strictjson"
)

const (
	// HeartbeatSchemaVersion identifies the persisted heartbeat.json format.
	HeartbeatSchemaVersion = "doorman.heartbeat.v1"
	// MaxHeartbeatBytes caps heartbeat.json reads.
	MaxHeartbeatBytes = 32768
)

// ErrInvalidHeartbeat indicates malformed or non-regular heartbeat.json content.
var ErrInvalidHeartbeat = errors.New("invalid heartbeat")

// Heartbeat records the latest sweep daemon health snapshot in heartbeat.json.
type Heartbeat struct {
	Schema           string   `json:"schema"`
	Status           string   `json:"status"`
	UpdatedAtUnix    int64    `json:"updated_at_unix"`
	PID              int      `json:"pid"`
	StuckGHPIDs      []int    `json:"stuck_gh_pids"`
	OverdueWatches   []string `json:"overdue_watches"`
	ActiveWatches    int      `json:"active_watches"`
	LastBellhopError string   `json:"last_bellhop_error,omitempty"`
}

var heartbeatAllowedKeys = keySet(
	"schema", "status", "updated_at_unix", "pid",
	"stuck_gh_pids", "overdue_watches", "active_watches", "last_bellhop_error",
)

// WriteHeartbeat validates and atomically persists heartbeat.json (0600, fsync file, rename, fsync dir).
func (s *Store) WriteHeartbeat(hb Heartbeat) error {
	if hb.Schema == "" {
		hb.Schema = HeartbeatSchemaVersion
	}
	if hb.Status == "" {
		hb.Status = "ok"
	}
	if hb.StuckGHPIDs == nil {
		hb.StuckGHPIDs = []int{}
	}
	if hb.OverdueWatches == nil {
		hb.OverdueWatches = []string{}
	}
	if err := validateHeartbeatForWrite(hb); err != nil {
		return err
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(hb); err != nil {
		return fmt.Errorf("encode heartbeat.json: %w", err)
	}
	if err := atomicWriteFile(s.supportDir, ".heartbeat-*.tmp", s.heartbeatPath, buf.Bytes(), 0o600); err != nil {
		if errors.Is(err, strictjson.ErrSymlink) || errors.Is(err, strictjson.ErrNotRegularFile) {
			return fmt.Errorf("%w: %w", ErrInvalidHeartbeat, err)
		}
		return err
	}
	return nil
}

func validateHeartbeatForWrite(hb Heartbeat) error {
	if hb.Schema != HeartbeatSchemaVersion {
		return fmt.Errorf("%w: invalid schema %q", ErrInvalidHeartbeat, hb.Schema)
	}
	if hb.PID < 0 || hb.PID > math.MaxInt32 {
		return fmt.Errorf("%w: invalid pid %d", ErrInvalidHeartbeat, hb.PID)
	}
	if hb.ActiveWatches < 0 || hb.ActiveWatches > math.MaxInt32 {
		return fmt.Errorf("%w: invalid active_watches %d", ErrInvalidHeartbeat, hb.ActiveWatches)
	}
	for _, pid := range hb.StuckGHPIDs {
		if pid <= 0 || pid > math.MaxInt32 {
			return fmt.Errorf("%w: invalid stuck_gh_pids entry %d", ErrInvalidHeartbeat, pid)
		}
	}
	return nil
}

// ReadHeartbeat reads and strictly parses heartbeat.json without following symlinks.
// It returns (nil, false, nil) when heartbeat.json does not exist.
func (s *Store) ReadHeartbeat() (*Heartbeat, bool, error) {
	raw, err := strictjson.ReadRegularFileBounded(s.heartbeatPath, MaxHeartbeatBytes)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, false, nil
		}
		if errors.Is(err, strictjson.ErrSymlink) || errors.Is(err, strictjson.ErrNotRegularFile) || errors.Is(err, strictjson.ErrFileTooLarge) {
			return nil, false, fmt.Errorf("%w: %w", ErrInvalidHeartbeat, err)
		}
		return nil, false, fmt.Errorf("read heartbeat.json: %w", err)
	}
	hb, err := ParseHeartbeat(raw)
	if err != nil {
		return nil, false, err
	}
	return hb, true, nil
}

// ParseHeartbeat strictly parses a heartbeat.json payload.
func ParseHeartbeat(data []byte) (*Heartbeat, error) {
	root, err := strictjson.Parse(data)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidHeartbeat, err)
	}
	obj, ok := root.Object()
	if !ok {
		return nil, fmt.Errorf("%w: root must be an object", ErrInvalidHeartbeat)
	}
	for k := range obj {
		if _, allowed := heartbeatAllowedKeys[k]; !allowed {
			return nil, fmt.Errorf("%w: unknown field %q", ErrInvalidHeartbeat, k)
		}
	}

	hb := &Heartbeat{
		Schema:         HeartbeatSchemaVersion,
		Status:         "ok",
		StuckGHPIDs:    []int{},
		OverdueWatches: []string{},
	}

	if v, exists := obj["schema"]; exists {
		s, ok := v.String()
		if !ok || s != HeartbeatSchemaVersion {
			return nil, fmt.Errorf("%w: invalid schema", ErrInvalidHeartbeat)
		}
		hb.Schema = s
	}
	if v, exists := obj["status"]; exists {
		s, ok := v.String()
		if !ok || s == "" {
			return nil, fmt.Errorf("%w: invalid status", ErrInvalidHeartbeat)
		}
		hb.Status = s
	}
	if v, exists := obj["updated_at_unix"]; exists {
		iv, ok := v.Int64()
		if !ok {
			return nil, fmt.Errorf("%w: invalid updated_at_unix", ErrInvalidHeartbeat)
		}
		hb.UpdatedAtUnix = iv
	}
	if v, exists := obj["pid"]; exists {
		iv, ok := v.Int64()
		if !ok || iv < 0 || iv > math.MaxInt32 {
			return nil, fmt.Errorf("%w: invalid pid", ErrInvalidHeartbeat)
		}
		hb.PID = int(iv)
	}
	if v, exists := obj["active_watches"]; exists {
		iv, ok := v.Int64()
		if !ok || iv < 0 || iv > math.MaxInt32 {
			return nil, fmt.Errorf("%w: invalid active_watches", ErrInvalidHeartbeat)
		}
		hb.ActiveWatches = int(iv)
	}
	if v, exists := obj["last_bellhop_error"]; exists {
		s, ok := v.String()
		if !ok {
			return nil, fmt.Errorf("%w: invalid last_bellhop_error", ErrInvalidHeartbeat)
		}
		hb.LastBellhopError = s
	}
	if v, exists := obj["stuck_gh_pids"]; exists && !v.IsNull() {
		arr, ok := v.Array()
		if !ok {
			return nil, fmt.Errorf("%w: stuck_gh_pids must be an array", ErrInvalidHeartbeat)
		}
		pids := make([]int, 0, len(arr))
		for _, elem := range arr {
			iv, ok := elem.Int64()
			if !ok || iv <= 0 || iv > math.MaxInt32 {
				return nil, fmt.Errorf("%w: invalid pid in stuck_gh_pids", ErrInvalidHeartbeat)
			}
			pids = append(pids, int(iv))
		}
		hb.StuckGHPIDs = pids
	}
	if v, exists := obj["overdue_watches"]; exists && !v.IsNull() {
		arr, ok := v.Array()
		if !ok {
			return nil, fmt.Errorf("%w: overdue_watches must be an array", ErrInvalidHeartbeat)
		}
		watches := make([]string, 0, len(arr))
		for _, elem := range arr {
			s, ok := elem.String()
			if !ok {
				return nil, fmt.Errorf("%w: invalid entry in overdue_watches", ErrInvalidHeartbeat)
			}
			watches = append(watches, s)
		}
		hb.OverdueWatches = watches
	}

	return hb, nil
}
