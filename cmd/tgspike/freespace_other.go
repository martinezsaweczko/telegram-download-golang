//go:build !unix

package main

// freeBytes cannot check free space on this platform.
func freeBytes(string) (free int64, known bool, err error) {
	return 0, false, nil
}
