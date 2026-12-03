package nativeartifact

import (
	"bytes"
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/fuseone-io/fusescope/pkg/errors"
)

const (
	cgroup2Magic   = 0x63677270
	workerMemory   = 256 << 20
	workerCPU      = 5
	workerDeadline = 10 * time.Second
)

func runIndexWorker(ctx context.Context, cgroupRoot string, key BinaryKey, input []byte) (index []byte, err error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var fs syscall.Statfs_t
	if cgroupRoot == "" || syscall.Statfs(cgroupRoot, &fs) != nil || fs.Type != cgroup2Magic {
		return nil, errors.NewInternalf(errWorkerUnavailable, "native index worker requires a delegated cgroup v2 subtree")
	}
	group, err := os.MkdirTemp(cgroupRoot, "fusescope-native-")
	if err != nil {
		return nil, errors.WrapInternalf(err, errWorkerUnavailable, "failed to allocate native index worker cgroup")
	}
	defer func() {
		if cleanupErr := os.Remove(group); cleanupErr != nil && err == nil {
			index = nil
			err = errors.WrapInternalf(cleanupErr, errWorkerUnavailable, "failed to remove native index worker cgroup")
		}
	}()
	if err := writeCgroupLimit(group, "memory.max", strconv.Itoa(workerMemory)); err != nil {
		return nil, err
	}
	if err := writeCgroupLimit(group, "memory.swap.max", "0"); err != nil {
		return nil, err
	}
	dir, err := os.Open(group)
	if err != nil {
		return nil, errors.WrapInternalf(err, errWorkerUnavailable, "failed to open native index worker cgroup")
	}
	defer dir.Close()

	ctx, cancel := context.WithTimeout(ctx, workerDeadline)
	defer cancel()
	// Use the running image so a server upgrade cannot change the worker's index version.
	command := exec.CommandContext(ctx, "/proc/self/exe", IndexWorkerArgument, key.Kind, key.Identity, key.Architecture)
	command.SysProcAttr = &syscall.SysProcAttr{UseCgroupFD: true, CgroupFD: int(dir.Fd())}
	command.Env = []string{"GOMAXPROCS=1", "GOMEMLIMIT=192MiB", "GOTRACEBACK=none"}
	command.WaitDelay = time.Second
	command.Stdin = bytes.NewReader(input)
	output := &indexOutput{}
	command.Stdout = output
	if err := command.Start(); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, errors.WrapInternalf(err, errWorkerUnavailable, "failed to start isolated native index worker")
	}
	if err := command.Wait(); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, errors.NewInvalidInputf(errInvalidSymbols, "native binary was rejected or exceeded the index worker limits")
	}
	if output.data.Len() == 0 {
		return nil, errors.NewInvalidInputf(errInvalidSymbols, "native index worker produced no index")
	}
	return output.data.Bytes(), nil
}

func writeCgroupLimit(group, control, value string) error {
	file, err := os.OpenFile(filepath.Join(group, control), os.O_WRONLY, 0)
	if err != nil {
		return errors.WrapInternalf(err, errWorkerUnavailable, "native index worker memory controller is unavailable")
	}
	_, writeErr := io.WriteString(file, value)
	if err := errors.Join(writeErr, file.Close()); err != nil {
		return errors.WrapInternalf(err, errWorkerUnavailable, "failed to apply native index worker memory limit")
	}
	return nil
}

type indexOutput struct {
	data bytes.Buffer
}

func (output *indexOutput) Write(data []byte) (int, error) {
	if len(data) > maxIndexBytes-output.data.Len() {
		return 0, errors.NewInvalidInputf(errInvalidSymbols, "native index worker exceeded its output limit")
	}
	return output.data.Write(data)
}

func setIndexWorkerLimits() error {
	if err := checkIndexWorkerMemory(); err != nil {
		return err
	}
	if err := syscall.Setrlimit(syscall.RLIMIT_CORE, &syscall.Rlimit{}); err != nil {
		return err
	}
	return syscall.Setrlimit(syscall.RLIMIT_CPU, &syscall.Rlimit{Cur: workerCPU, Max: workerCPU})
}

func checkIndexWorkerMemory() error {
	membership, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		return err
	}
	group, found := strings.CutPrefix(strings.TrimSpace(string(membership)), "0::")
	if !found {
		return errors.NewInternalf(errWorkerUnavailable, "native index worker did not start under cgroup v2")
	}
	dir := filepath.Join("/sys/fs/cgroup", group)
	memory, err := os.ReadFile(filepath.Join(dir, "memory.max"))
	if err != nil {
		return err
	}
	maximum, err := strconv.Atoi(strings.TrimSpace(string(memory)))
	if err != nil || maximum <= 0 || maximum > workerMemory {
		return errors.NewInternalf(errWorkerUnavailable, "native index worker memory limit is unavailable")
	}
	swap, err := os.ReadFile(filepath.Join(dir, "memory.swap.max"))
	if err != nil {
		return err
	}
	if strings.TrimSpace(string(swap)) != "0" {
		return errors.NewInternalf(errWorkerUnavailable, "native index worker swap must be disabled")
	}
	return nil
}
