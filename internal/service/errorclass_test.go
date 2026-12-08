package service

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"strings"
	"testing"
	"time"
)

func TestErrorClass(t *testing.T) {
	pathErr := &fs.PathError{Op: "open", Path: "/data/downloads/1001/secret-name.pdf", Err: errors.New("input/output error")}
	tests := []struct {
		name string
		err  error
		want string
	}{
		{"nil", nil, ""},
		{"rpc", fmt.Errorf("fetch: %w", &RPCError{Code: 400, Type: "FILE_REFERENCE_EXPIRED"}), "telegram:FILE_REFERENCE_EXPIRED"},
		{"rpc type with junk", &RPCError{Code: 400, Type: "BAD type\n<script>"}, "telegram:BAD"},
		{"rpc type empty", &RPCError{Code: 500}, "telegram:UNKNOWN"},
		{"rpc type long", &RPCError{Type: strings.Repeat("A", 200)}, "telegram:" + strings.Repeat("A", maxRPCTypeLen)},
		{"flood", &FloodWaitError{Wait: time.Minute}, "telegram:FLOOD_WAIT"},
		{"client", &ClientError{Cause: "*net.OpError"}, "telegram:client"},
		{"telegram hash", ErrHashMismatch, ClassHashMismatch},
		{"content hash", ErrContentHashMismatch, ClassHashMismatch},
		{"size mismatch", &SizeMismatchError{Written: 1, Want: 2}, ClassSizeMismatch},
		{"incomplete", &IncompleteDownloadError{Written: 1, Want: 2}, ClassSizeMismatch},
		{"not readable", ErrChannelNotReadable, ClassChannelNotReadable},
		{"too large", &FileTooLargeError{Size: 2, Max: 1}, ClassTooLarge},
		{"no space", &NoSpaceError{}, ClassNoSpace},
		{"bad path", ErrInvalidStoredPath, ClassBadPath},
		{"fenced", fmt.Errorf("x: %w", ErrFenced), ClassFenced},
		{"verdict", &VerdictError{Verdict: VerdictNoforwardsChannel}, "verdict:noforwards_channel"},
		{"canceled", fmt.Errorf("x: %w", context.Canceled), ClassCanceled},
		{"deadline", context.DeadlineExceeded, ClassTimeout},
		{"storage io", WithClass(ClassStorageIO, pathErr), ClassStorageIO},
		{"db", WithClass(ClassDB, errors.New("Error 1205: Lock wait timeout exceeded")), ClassDB},
		// A Telegram error seen through the storage keeps its class.
		{"telegram through storage", WithClass(ClassStorageIO, &RPCError{Type: "FILE_ID_INVALID"}), "telegram:FILE_ID_INVALID"},
		{"unknown", pathErr, ClassInternal},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := ErrorClass(tt.err); got != tt.want {
				t.Errorf("ErrorClass() = %q, want %q", got, tt.want)
			}
		})
	}
	if WithClass(ClassDB, nil) != nil {
		t.Error("WithClass(nil) != nil")
	}
}

func TestSaturatingArithmetic(t *testing.T) {
	tests := []struct {
		a, b, add, sub int64
	}{
		{1, 2, 3, -1},
		{math.MaxInt64, 1, math.MaxInt64, math.MaxInt64 - 1},
		{math.MinInt64, -1, math.MinInt64, math.MinInt64 + 1},
		{0, math.MinInt64, math.MinInt64, math.MaxInt64},
		{-5, math.MaxInt64, math.MaxInt64 - 5, math.MinInt64},
	}
	for _, tt := range tests {
		if got := satAdd(tt.a, tt.b); got != tt.add {
			t.Errorf("satAdd(%d, %d) = %d, want %d", tt.a, tt.b, got, tt.add)
		}
		if got := satSub(tt.a, tt.b); got != tt.sub {
			t.Errorf("satSub(%d, %d) = %d, want %d", tt.a, tt.b, got, tt.sub)
		}
	}
	if c := (DiskUsage{UsedBytes: math.MaxInt64, AvailableBytes: 10}).CapacityBytes(); c != math.MaxInt64 {
		t.Errorf("CapacityBytes() = %d, want saturated", c)
	}
}
