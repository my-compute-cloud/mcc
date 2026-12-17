package tart

import "golang.org/x/sys/unix"

// maxVnodes is the Mac's kern.maxvnodes: how many files the kernel can have in use at once,
// open ones included, for everything it runs.
func maxVnodes() int {
	n, err := unix.SysctlUint32("kern.maxvnodes")
	if err != nil {
		return 0
	}
	return int(n)
}
