//go:build windows

package proc

import (
	"fmt"
	"io"
	"os/exec"
	"sync"
	"syscall"
	"unsafe"
)

const (
	jobObjectExtendedLimitInformation   = 9
	jobObjectBasicAccountingInformation = 1
	jobObjectLimitKillOnJobClose        = 0x2000
)

var (
	k32              = syscall.NewLazyDLL("kernel32.dll")
	pCreateJobObject = k32.NewProc("CreateJobObjectW")
	pSetInfoJob      = k32.NewProc("SetInformationJobObject")
	pAssignToJob     = k32.NewProc("AssignProcessToJobObject")
	pTerminateJob    = k32.NewProc("TerminateJobObject")
	pQueryJob        = k32.NewProc("QueryInformationJobObject")
	pGetProcessTimes = k32.NewProc("GetProcessTimes")
)

type treeControl struct {
	mu     sync.Mutex
	job    syscall.Handle
	cmd    *exec.Cmd
	stdout io.ReadCloser
	stderr io.ReadCloser
}

func (t *treeControl) stdoutR() io.ReadCloser { return t.stdout }
func (t *treeControl) stderrR() io.ReadCloser { return t.stderr }

// launch 先启动标准库 exec.Cmd（由 Go 运行时正确处理匿名管道继承与句柄），
// 紧接着 AssignProcessToJobObject 并设置 KILL_ON_JOB_CLOSE。
// 已知边界：cmd.Start 与 Assign 之间子进程若极快 fork 孙进程，孙进程可能不在 Job 内；
// 因此对回收结论始终以 ActiveProcesses 计数核验，未归零不标 ProcessTreeReaped。
func launch(dir string, env []string, argv []string) (*exec.Cmd, *treeControl, StartRecord, error) {
	var job syscall.Handle
	h, _, callErr := pCreateJobObject.Call(0, 0)
	if h == 0 {
		return nil, nil, StartRecord{}, fmt.Errorf("CreateJobObject: %w", callErr)
	}
	job = syscall.Handle(h)

	// 用真实结构体字段让编译器计算精确大小与对齐（64 位下为 144 字节）。
	type basicLimitInfo struct {
		PerProcessUserTimeLimit int64
		PerJobUserTimeLimit     int64
		LimitFlags              uint32
		MinimumWorkingSetSize   uintptr
		MaximumWorkingSetSize   uintptr
		ActiveProcessLimit      uint32
		Affinity                uintptr
		PriorityClass           uint32
		SchedulingClass         uint32
	}
	type ioCounters struct {
		ReadOperationCount  uint64
		WriteOperationCount uint64
		OtherOperationCount uint64
		ReadTransferCount   uint64
		WriteTransferCount  uint64
		OtherTransferCount  uint64
	}
	type extendedLimitInfo struct {
		BasicLimitInformation basicLimitInfo
		IoInfo                ioCounters
		ProcessMemoryLimit    uintptr
		JobMemoryLimit        uintptr
		PeakProcessMemoryUsed uintptr
		PeakJobMemoryUsed     uintptr
	}
	limits := extendedLimitInfo{}
	limits.BasicLimitInformation.LimitFlags = jobObjectLimitKillOnJobClose
	ok, _, setErr := pSetInfoJob.Call(uintptr(job), jobObjectExtendedLimitInformation, uintptr(unsafe.Pointer(&limits)), unsafe.Sizeof(limits))
	if ok == 0 {
		_ = syscall.CloseHandle(job)
		return nil, nil, StartRecord{}, fmt.Errorf("SetInformationJobObject: %w", setErr)
	}

	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Dir = dir
	if env != nil {
		cmd.Env = env
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{
		CreationFlags: syscall.CREATE_NEW_PROCESS_GROUP,
		HideWindow:    true,
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = syscall.CloseHandle(job)
		return nil, nil, StartRecord{}, err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		_ = syscall.CloseHandle(job)
		return nil, nil, StartRecord{}, err
	}
	if err := cmd.Start(); err != nil {
		_ = syscall.CloseHandle(job)
		return nil, nil, StartRecord{}, err
	}
	procHandle, openErr := syscall.OpenProcess(0x0100|syscall.PROCESS_TERMINATE|syscall.SYNCHRONIZE, false, uint32(cmd.Process.Pid))
	if openErr != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		_ = syscall.CloseHandle(job)
		return nil, nil, StartRecord{}, fmt.Errorf("OpenProcess pid=%d: %w", cmd.Process.Pid, openErr)
	}
	defer syscall.CloseHandle(procHandle)
	ok, _, assignErr := pAssignToJob.Call(uintptr(job), uintptr(procHandle))
	if ok == 0 {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		_ = syscall.CloseHandle(job)
		return nil, nil, StartRecord{}, fmt.Errorf("AssignProcessToJobObject pid=%d: %w", cmd.Process.Pid, assignErr)
	}
	ctl := &treeControl{job: job, cmd: cmd, stdout: stdout, stderr: stderr}
	start := StartRecord{
		PID:         cmd.Process.Pid,
		Affiliation: "windows-job",
		Identity:    creationToken(procHandle),
	}
	return cmd, ctl, start, nil
}

func creationToken(h syscall.Handle) []byte {
	var c, e, k, u syscall.Filetime
	ok, _, _ := pGetProcessTimes.Call(uintptr(h), uintptr(unsafe.Pointer(&c)), uintptr(unsafe.Pointer(&e)), uintptr(unsafe.Pointer(&k)), uintptr(unsafe.Pointer(&u)))
	if ok == 0 {
		return nil
	}
	b := make([]byte, 8)
	*(*uint64)(unsafe.Pointer(&b[0])) = uint64(c.HighDateTime)<<32 | uint64(c.LowDateTime)
	return b
}

func (t *treeControl) terminate() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.job != 0 {
		// TerminateJobObject 杀掉 Job 内所有进程，包括未脱离 Job 的孙进程。
		ok, _, callErr := pTerminateJob.Call(uintptr(t.job), 1)
		if ok == 0 {
			return fmt.Errorf("TerminateJobObject: %w", callErr)
		}
		_ = syscall.CloseHandle(t.job)
		t.job = 0
	}
	if t.cmd != nil && t.cmd.Process != nil {
		_ = t.cmd.Process.Kill()
	}
	return nil
}

func (t *treeControl) treeActive() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.job == 0 {
		return false
	}
	// JOBOBJECT_BASIC_ACCOUNTING_INFORMATION：4 个 LARGE_INTEGER(32B) + TotalPageFaultCount/TotalProcesses(8B) 后，ActiveProcesses 在偏移 40。
	buf := make([]byte, 48)
	ok, _, _ := pQueryJob.Call(uintptr(t.job), jobObjectBasicAccountingInformation, uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)), 0)
	if ok == 0 {
		// Job 句柄已随 terminate 关闭，说明 Job 已销毁（KILL_ON_JOB_CLOSE）。
		return false
	}
	active := *(*uint32)(unsafe.Pointer(&buf[40]))
	return active > 0
}

func killProcessForTest(pid int) error {
	h, err := syscall.OpenProcess(syscall.PROCESS_TERMINATE, false, uint32(pid))
	if err != nil {
		return err
	}
	defer syscall.CloseHandle(h)
	return syscall.TerminateProcess(h, 1)
}

func processAliveForTest(pid int) bool {
	if pid <= 0 {
		return false
	}
	h, err := syscall.OpenProcess(syscall.PROCESS_QUERY_INFORMATION, false, uint32(pid))
	if err != nil {
		return false
	}
	defer syscall.CloseHandle(h)
	var code uint32
	err = syscall.GetExitCodeProcess(h, &code)
	return err == nil && code == 259 // STILL_ACTIVE
}
