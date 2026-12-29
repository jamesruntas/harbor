package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"unsafe"

	"golang.org/x/sys/windows"
)

var procSHFileOperation = windows.NewLazySystemDLL("shell32.dll").NewProc("SHFileOperationW")

// SHFILEOPSTRUCTW
type shFileOp struct {
	hwnd          uintptr
	fn            uint32
	from, to      *uint16
	flags         uint16
	aborted       int32
	nameMappings  uintptr
	progressTitle *uint16
}

// recycle moves a file to the Windows Recycle Bin.
func recycle(path string) error {
	const (
		foDelete           = 3
		fofSilent          = 0x0004
		fofNoConfirmation  = 0x0010
		fofAllowUndo       = 0x0040 // the Recycle Bin, rather than deleting
		fofNoErrorUI       = 0x0400
		fofWantNukeWarning = 0x4000 // ask on the PC if it cannot go to the Recycle Bin
	)
	abs, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	from, err := windows.UTF16FromString(abs)
	if err != nil {
		return err
	}
	from = append(from, 0) // the list of files ends with an empty one

	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	op := shFileOp{
		fn:    foDelete,
		from:  &from[0],
		flags: fofSilent | fofNoConfirmation | fofAllowUndo | fofNoErrorUI | fofWantNukeWarning,
	}
	code, _, _ := procSHFileOperation.Call(uintptr(unsafe.Pointer(&op)))
	runtime.KeepAlive(from)
	if code != 0 {
		return fmt.Errorf("Windows could not move it to the Recycle Bin (error 0x%x)", code)
	}
	if op.aborted != 0 {
		return errors.New("moving it to the Recycle Bin was cancelled")
	}
	if _, err := os.Stat(abs); err == nil {
		return errors.New("the file is still there")
	}
	return nil
}
