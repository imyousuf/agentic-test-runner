package cli

import "syscall"

// detachAttr takes the recorder off the caller's console, which is the closest
// Windows comes to a session of its own. A process group alone keeps it on the
// console, and closing that window would end the recording.
func detachAttr() *syscall.SysProcAttr {
	const (
		detachedProcess       = 0x00000008
		createNewProcessGroup = 0x00000200
	)
	return &syscall.SysProcAttr{CreationFlags: detachedProcess | createNewProcessGroup}
}
