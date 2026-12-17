//go:build !darwin

package tart

// maxVnodes is 0 off a Mac, where Tart does not run.
func maxVnodes() int { return 0 }
