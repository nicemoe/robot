package logs

import (
	"os"
	"syscall"
)

const (
	winEnableProcessedOutput           = 0x0001
	winEnableWrapAtEOLOutput           = 0x0002
	winEnableVirtualTerminalProcessing = 0x0004
)

var procSetConsoleMode = syscall.NewLazyDLL("kernel32.dll").NewProc("SetConsoleMode")

func enableConsoleColor(file *os.File) bool {
	if file == nil {
		return false
	}
	info, err := file.Stat()
	if err != nil || info.Mode()&os.ModeCharDevice == 0 {
		return false
	}
	handle := syscall.Handle(file.Fd())
	var mode uint32
	if err := syscall.GetConsoleMode(handle, &mode); err != nil {
		return false
	}
	mode |= winEnableProcessedOutput | winEnableWrapAtEOLOutput | winEnableVirtualTerminalProcessing
	ret, _, _ := procSetConsoleMode.Call(uintptr(handle), uintptr(mode))
	return ret != 0
}
