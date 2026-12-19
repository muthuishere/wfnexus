//go:build linux

package stepexec

import (
	"os"
	"syscall"
)

func init() {
	statHelper = func(p string) (helperInfo, error) {
		fi, err := os.Stat(p)
		if err != nil {
			return helperInfo{}, err
		}
		hi := helperInfo{exists: true, regular: fi.Mode().IsRegular(), uid: -1, gid: -1, mode: fi.Mode()}
		if st, ok := fi.Sys().(*syscall.Stat_t); ok {
			hi.uid, hi.gid = int(st.Uid), int(st.Gid)
		}
		return hi, nil
	}
}
