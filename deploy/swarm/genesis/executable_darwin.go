package genesis

import (
	"encoding/binary"
	"errors"
	"os"
	"reflect"
	"syscall"
	"unsafe"
)

// openExecutable opens the installation path and compares it with the file that
// the kernel mapped for this code. A replaced path names another file.
func openExecutable() (*os.File, error) {
	path, err := os.Executable()
	if err != nil {
		return nil, err
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	device, inode, ok := mappedFile(reflect.ValueOf(openExecutable).Pointer())
	if err == nil && ok {
		if s, known := info.Sys().(*syscall.Stat_t); known && uint32(s.Dev) == device && s.Ino == inode {
			return f, nil
		}
	}
	f.Close()
	return nil, errors.New("executable_replaced")
}

// mappedFile asks proc_info(PROC_PIDREGIONPATHINFO) for the file behind an
// address. The vnode starts after the 96 bytes of struct proc_regioninfo.
func mappedFile(address uintptr) (uint32, uint64, bool) {
	const processCall, regionPath, region = 2, 8, 96
	var info [1272]byte // struct proc_regionwithpathinfo
	n, _, errno := syscall.Syscall6(syscall.SYS_PROC_INFO, processCall, uintptr(os.Getpid()), regionPath, address, uintptr(unsafe.Pointer(&info[0])), uintptr(len(info)))
	if errno != 0 || n != uintptr(len(info)) {
		return 0, 0, false
	}
	return binary.LittleEndian.Uint32(info[region:]), binary.LittleEndian.Uint64(info[region+8:]), true
}
