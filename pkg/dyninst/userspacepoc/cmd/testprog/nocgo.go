//go:build !cgo

package main

// cgoAdd stands in for the cgo call of cgo builds.
//
//go:noinline
func cgoAdd(a, b int) int { return a + b }
