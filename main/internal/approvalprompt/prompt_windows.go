package approvalprompt

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

const workerFlag = "--internal-aact-approval-prompt"

// IsWorkerInvocation identifies the executable's private prompt mode.
func IsWorkerInvocation(args []string) bool {
	return len(args) == 1 && args[0] == workerFlag
}

// RunWorker handles one credential prompt in a disposable Windows process.
func RunWorker() int {
	input, err := io.ReadAll(io.LimitReader(os.Stdin, maxMessageBytes+1))
	if err != nil || validateMessage(string(input)) != nil {
		return workerFailed
	}
	return verifyWindowsUser(string(input))
}

func prompt(ctx context.Context, message string) (Outcome, error) {
	executable, err := os.Executable()
	if err != nil {
		return Unavailable, err
	}
	worker := exec.CommandContext(ctx, executable, workerFlag)
	worker.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_NO_WINDOW}
	input, parent, err := os.Pipe()
	if err != nil {
		return Unavailable, err
	}
	defer input.Close()
	defer parent.Close()
	worker.Stdin = input
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return Unavailable, fmt.Errorf("create approval worker job: %w", err)
	}
	defer windows.CloseHandle(job)
	limits := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{}
	limits.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	if _, err := windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&limits)), uint32(unsafe.Sizeof(limits))); err != nil {
		return Unavailable, fmt.Errorf("configure approval worker job: %w", err)
	}
	if err := worker.Start(); err != nil {
		return workerResult(ctx, err)
	}
	input.Close()
	// The worker will wait for input until the job can guarantee cleanup on
	// parent exit. CredUI has no cancellation handle for its native dialog.
	process, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE,
		false, uint32(worker.Process.Pid))
	if err == nil {
		err = windows.AssignProcessToJobObject(job, process)
		windows.CloseHandle(process)
	}
	if err != nil {
		worker.Process.Kill()
		worker.Wait()
		return Unavailable, fmt.Errorf("attach approval worker to job: %w", err)
	}
	_, err = io.WriteString(parent, message)
	parent.Close()
	result := worker.Wait()
	if err != nil {
		return Unavailable, fmt.Errorf("send approval text to Windows worker: %w", err)
	}
	return workerResult(ctx, result)
}
