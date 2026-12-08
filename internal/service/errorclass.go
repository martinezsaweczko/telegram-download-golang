package service

import (
	"context"
	"errors"
	"strings"
)

// Error classes: short, fixed strings stored in documents.last_error and
// logged in place of an error's text, which may hold file system paths,
// driver messages or text from Telegram.
const (
	ClassStorageIO          = "storage_io"
	ClassDB                 = "db"
	ClassHashMismatch       = "hash_mismatch"
	ClassSizeMismatch       = "size_mismatch"
	ClassTooLarge           = "too_large"
	ClassNoSpace            = "no_space"
	ClassChannelNotReadable = "channel_not_readable"
	ClassBadPath            = "bad_path"
	ClassFenced             = "fenced"
	ClassCanceled           = "canceled"
	ClassTimeout            = "timeout"
	ClassInternal           = "internal"
	// ClassTelegramPrefix starts the class of a Telegram error, followed
	// by the RPC type (telegram:FILE_REFERENCE_EXPIRED), FLOOD_WAIT or
	// client.
	ClassTelegramPrefix = "telegram:"
)

// maxRPCTypeLen bounds the RPC type kept in a class.
const maxRPCTypeLen = 64

// ClassifiedError tags an error with the class of the operation that
// failed, for errors that have no recognizable type of their own, such as a
// driver error (ClassDB) or a file system error (ClassStorageIO).
type ClassifiedError struct {
	Class string
	Err   error
}

func (e *ClassifiedError) Error() string { return e.Class + ": " + e.Err.Error() }

func (e *ClassifiedError) Unwrap() error { return e.Err }

// WithClass tags err with class; nil stays nil.
func WithClass(class string, err error) error {
	if err == nil {
		return nil
	}
	return &ClassifiedError{Class: class, Err: err}
}

// ErrorClass returns the fixed class of err. Recognized types win over a
// ClassifiedError tag, so a Telegram error that surfaced through a storage
// call keeps its Telegram class. An unknown error is ClassInternal.
func ErrorClass(err error) string {
	var (
		rpc        *RPCError
		flood      *FloodWaitError
		client     *ClientError
		size       *SizeMismatchError
		incomplete *IncompleteDownloadError
		noSpace    *NoSpaceError
		verdict    *VerdictError
		tagged     *ClassifiedError
	)
	switch {
	case err == nil:
		return ""
	case errors.Is(err, ErrFenced):
		return ClassFenced
	case errors.As(err, &flood):
		return ClassTelegramPrefix + "FLOOD_WAIT"
	case errors.As(err, &rpc):
		return ClassTelegramPrefix + rpcTypeClass(rpc.Type)
	case errors.As(err, &verdict):
		return "verdict:" + string(verdict.Verdict)
	case errors.Is(err, ErrHashMismatch), errors.Is(err, ErrContentHashMismatch):
		return ClassHashMismatch
	case errors.As(err, &size), errors.As(err, &incomplete):
		return ClassSizeMismatch
	case errors.Is(err, ErrChannelNotReadable):
		return ClassChannelNotReadable
	case errors.Is(err, ErrTooLarge):
		return ClassTooLarge
	case errors.As(err, &noSpace):
		return ClassNoSpace
	case errors.Is(err, ErrInvalidStoredPath):
		return ClassBadPath
	case errors.As(err, &client):
		return ClassTelegramPrefix + "client"
	case errors.Is(err, context.Canceled):
		return ClassCanceled
	case errors.Is(err, context.DeadlineExceeded):
		return ClassTimeout
	case errors.As(err, &tagged):
		return tagged.Class
	default:
		return ClassInternal
	}
}

// rpcTypeClass keeps only [A-Z0-9_] of an RPC type, bounded, so a class
// never carries arbitrary text.
func rpcTypeClass(t string) string {
	var b strings.Builder
	for _, r := range t {
		if b.Len() == maxRPCTypeLen {
			break
		}
		if (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' {
			b.WriteRune(r)
		}
	}
	if b.Len() == 0 {
		return "UNKNOWN"
	}
	return b.String()
}
