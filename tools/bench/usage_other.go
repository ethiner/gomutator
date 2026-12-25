//go:build !unix

package main

import "os"

// usageOf returns nothing: Windows only tells what the process itself used, without the test
// binaries and the go command, which do most of the work.
func usageOf(*os.ProcessState) usage { return usage{} }
