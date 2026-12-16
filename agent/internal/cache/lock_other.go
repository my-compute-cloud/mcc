//go:build !unix

package cache

func tryLock(string) (func(), bool) { return func() {}, true }
