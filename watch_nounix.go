//go:build !unix

package goplz

import "os"

func openNoBlock(path string) (*os.File, error) { return os.Open(path) }
