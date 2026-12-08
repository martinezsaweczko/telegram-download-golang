//go:build !linux

package filestore

import (
	"errors"
	"os"

	"github.com/martinezsaweczko/telegram-download-golang/internal/service"
)

// statfsUsage is only implemented on Linux, where the service runs.
func statfsUsage(*os.File) (service.DiskUsage, error) {
	return service.DiskUsage{}, errors.New("measuring storage usage is only supported on Linux")
}
