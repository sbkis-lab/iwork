//go:build !darwin && !linux

package main

func networkFilesystem(string) (string, bool) { return "", false }
