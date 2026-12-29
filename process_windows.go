package main

import (
	"os/exec"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// startHidden starts a console program without a console window. The program and
// whatever it starts share an invisible one, so FFmpeg opens no windows either.
// Windows ends them all when Harbor ends, even if Harbor crashes. Only what is started
// with CREATE_BREAKAWAY_FROM_JOB keeps running: the server does that for a backup.
func startHidden(cmd *exec.Cmd) (windows.Handle, error) {
	job, err := newJob()
	if err != nil {
		return 0, err
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_NO_WINDOW}
	if err := cmd.Start(); err != nil {
		windows.CloseHandle(job)
		return 0, err
	}
	process, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE, false, uint32(cmd.Process.Pid))
	if err == nil {
		err = windows.AssignProcessToJobObject(job, process)
		windows.CloseHandle(process)
	}
	if err != nil {
		cmd.Process.Kill()
		windows.CloseHandle(job)
		return 0, err
	}
	return job, nil
}

// newJob makes a group of processes that ends when its handle is closed, which
// Windows also does when Harbor itself ends.
func newJob() (windows.Handle, error) {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return 0, err
	}
	var info windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	info.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE | windows.JOB_OBJECT_LIMIT_BREAKAWAY_OK
	_, err = windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info)))
	if err != nil {
		windows.CloseHandle(job)
		return 0, err
	}
	return job, nil
}

// endJob stops everything in the group.
func endJob(job windows.Handle) {
	if job != 0 {
		windows.CloseHandle(job)
	}
}
