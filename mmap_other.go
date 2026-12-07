//go:build !unix

package golsp

import "os"

func mapFile(path string) ([]byte, bool, error) {
	b, err := os.ReadFile(path)
	return b, true, err
}

func unmapFile([]byte) {}
