package proctree

import (
	"fmt"
	"os/exec"
	"syscall"
	"unsafe"
)

// kernel32 と ntdll は KnownDLLs なので、いつもシステムのフォルダから読み込まれます。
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

// jobExtendedLimit は JOBOBJECT_EXTENDED_LIMIT_INFORMATION です。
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
	// C では BASIC_LIMIT_INFORMATION が 8 バイト境界に揃うが、32 ビットの Go は int64 を 4 バイト境界に
	// 置くので、その分を詰める(64 ビットでは 0 バイト)。
	_                     [8 - unsafe.Sizeof(uintptr(0))]byte
	IoInfo                [6]uint64 // IO_COUNTERS
	ProcessMemoryLimit    uintptr
	JobMemoryLimit        uintptr
	PeakProcessMemoryUsed uintptr
	PeakJobMemoryUsed     uintptr
}

// tree は、子とその子孫が入った Job Object です。
type tree struct {
	job syscall.Handle
}

// start は、cmd を止めたまま起動し、Job に入れてから動かします。止めたまま入れるので、子は Job に
// 入る前に孫を起こせません。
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
		// Job に入れる前に時間切れになったときのために、子そのものも止める。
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
		return nil, fmt.Errorf("テストのプロセスを Job Object に入れられませんでした: %w", err)
	}
	return &tree{job: job}, nil
}

// stop は、Job に残ったプロセスを全部止めて、Job を閉じます。
func (t *tree) stop() {
	terminateJob(t.job)
	syscall.CloseHandle(t.job)
}

func newJob() (syscall.Handle, error) {
	h, _, err := procCreateJobObjectW.Call(0, 0)
	if h == 0 {
		return 0, fmt.Errorf("Job Object を作れませんでした: %w", err)
	}
	job := syscall.Handle(h)
	info := jobExtendedLimit{LimitFlags: jobObjectLimitKillOnJobClose}
	r, _, err := procSetInformationJobObject.Call(uintptr(job), jobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)), unsafe.Sizeof(info))
	if r == 0 {
		syscall.CloseHandle(job)
		return 0, fmt.Errorf("Job Object を設定できませんでした: %w", err)
	}
	return job, nil
}

// attach は、止めたまま起動したプロセス pid を Job に入れて、動かします。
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
		return fmt.Errorf("NtResumeProcess が NTSTATUS 0x%08x を返しました", status)
	}
	return nil
}

func terminateJob(job syscall.Handle) {
	procTerminateJobObject.Call(uintptr(job), 1)
}
