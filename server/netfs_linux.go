package main

import "syscall"

func networkFilesystem(dir string) (string, bool) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return "", false
	}
	name, ok := networkFSMagic[int64(st.Type)&0xffffffff]
	return name, ok
}
