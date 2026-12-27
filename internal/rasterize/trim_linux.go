//go:build linux && cgo && !nocgo

package rasterize

/*
#include <malloc.h>

static void trim_c_heap(void) {
#if defined(__GLIBC__)
	malloc_trim(0);
#endif
}
*/
import "C"

func trimCHeap() { C.trim_c_heap() }
