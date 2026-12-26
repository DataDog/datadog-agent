//go:build cgo

package main

/*
static int cgo_add(int a, int b) { return a + b; }
*/
import "C"

func cgoAdd(a, b int) int { return int(C.cgo_add(C.int(a), C.int(b))) }
