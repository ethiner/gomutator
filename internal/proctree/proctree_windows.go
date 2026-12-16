package proctree

import (
	"fmt"
	"os/exec"
	"syscall"
	"unsafe"
)

// kernel32 and ntdll are KnownDLLs, so they are always loaded from the system directory.
var (
	kernel32                     = syscall.NewLazyDLL("kernel32.dll")
	ntdll                        = syscall.NewLazyDLL("ntdll.dll")
	procCreateJobObjectW         = kernel32.NewProc("CreateJobObjectW")
	procSetInformationJobObject  = kernel32.NewProc("SetInformationJobObject")
	procAssignProcessToJobObject = kernel32.NewProc("AssignProcessToJobObject")
	procTerminateJobObject       = kernel32.NewProc("TerminateJobObject")
	procNtResumeProcess          = ntdll.NewProc("NtResumeProcess")
)

const (
	createSuspended                   = 0x00000004
	processSetQuota                   = 0x0100
	processSuspendResume              = 0x0800
	jobObjectExtendedLimitInformation = 9
	jobObjectLimitKillOnJobClose      = 0x00002000
)

// jobExtendedLimit is JOBOBJECT_EXTENDED_LIMIT_INFORMATION.
type jobExtendedLimit struct {
	PerProcessUserTimeLimit int64
	PerJobUserTimeLimit     int64
	LimitFlags              uint32
	MinimumWorkingSetSize   uintptr
	MaximumWorkingSetSize   uintptr
	ActiveProcessLimit      uint32
	Affinity                uintptr
	PriorityClass           uint32
	SchedulingClass         uint32
	// In C, BASIC_LIMIT_INFORMATION is aligned to 8 bytes, but 32-bit Go aligns int64 to 4 bytes,
	// so pad the difference (0 bytes on 64-bit).
	_                     [8 - unsafe.Sizeof(uintptr(0))]byte
	IoInfo                [6]uint64 // IO_COUNTERS
	ProcessMemoryLimit    uintptr
	JobMemoryLimit        uintptr
	PeakProcessMemoryUsed uintptr
	PeakJobMemoryUsed     uintptr
}

// tree is the Job Object that contains the child and its descendants.
type tree struct {
	job syscall.Handle
}

// start starts cmd suspended, puts it into the job, and then resumes it. Because it is suspended
// until then, the child cannot start grandchildren before it is in the job.
func start(cmd *exec.Cmd) (*tree, error) {
	job, err := newJob()
	if err != nil {
		return nil, err
	}
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.CreationFlags |= createSuspended
	cmd.Cancel = func() error {
		terminateJob(job)
		// Kill the child itself too, in case of a timeout before it is put into the job.
		return cmd.Process.Kill()
	}
	if err := cmd.Start(); err != nil {
		syscall.CloseHandle(job)
		return nil, err
	}
	if err := attach(job, cmd.Process.Pid); err != nil {
		cmd.Process.Kill()
		cmd.Wait()
		syscall.CloseHandle(job)
		return nil, fmt.Errorf("could not assign the test process to a Job Object: %w", err)
	}
	return &tree{job: job}, nil
}

// stop kills all processes that remain in the job and closes the job.
func (t *tree) stop() {
	terminateJob(t.job)
	syscall.CloseHandle(t.job)
}

func newJob() (syscall.Handle, error) {
	h, _, err := procCreateJobObjectW.Call(0, 0)
	if h == 0 {
		return 0, fmt.Errorf("could not create a Job Object: %w", err)
	}
	job := syscall.Handle(h)
	info := jobExtendedLimit{LimitFlags: jobObjectLimitKillOnJobClose}
	r, _, err := procSetInformationJobObject.Call(uintptr(job), jobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)), unsafe.Sizeof(info))
	if r == 0 {
		syscall.CloseHandle(job)
		return 0, fmt.Errorf("could not configure the Job Object: %w", err)
	}
	return job, nil
}

// attach puts the process pid, which was started suspended, into the job and resumes it.
func attach(job syscall.Handle, pid int) error {
	h, err := syscall.OpenProcess(processSetQuota|syscall.PROCESS_TERMINATE|processSuspendResume, false, uint32(pid))
	if err != nil {
		return err
	}
	defer syscall.CloseHandle(h)
	if r, _, err := procAssignProcessToJobObject.Call(uintptr(job), uintptr(h)); r == 0 {
		return err
	}
	if status, _, _ := procNtResumeProcess.Call(uintptr(h)); status != 0 {
		return fmt.Errorf("NtResumeProcess returned NTSTATUS 0x%08x", status)
	}
	return nil
}

func terminateJob(job syscall.Handle) {
	procTerminateJobObject.Call(uintptr(job), 1)
}
