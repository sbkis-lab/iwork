package main

import "strings"

// Network filesystems by the names macOS reports and the magic numbers Linux
// does. FUSE is included because sshfs and most cloud-drive mounts are FUSE.
var networkFSNames = []string{"nfs", "smbfs", "cifs", "afpfs", "webdav", "ftp", "macfuse", "osxfuse", "fuse"}

var networkFSMagic = map[int64]string{
	0x6969:     "nfs",
	0x517b:     "smb",
	0xff534d42: "cifs",
	0xfe534d42: "smb2",
	0x65735546: "fuse",
	0x00c36400: "ceph",
	0x01021997: "9p",
	0x5346414f: "afs",
}

func isNetworkFSName(name string) bool {
	name = strings.ToLower(name)
	for _, n := range networkFSNames {
		if name == n || strings.HasPrefix(name, n) {
			return true
		}
	}
	return false
}
