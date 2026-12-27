//go:build !(linux && cgo && !nocgo)

package rasterize

func trimCHeap() {}
