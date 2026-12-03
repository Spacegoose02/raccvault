//go:build !unix

package main

func diskSpace(path string) (free, total int64) { return 0, 0 }
