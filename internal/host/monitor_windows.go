//go:build windows

package host

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"github.com/melodic-software/ci-runner/internal/model"
)

var (
	monitorKernel32          = syscall.NewLazyDLL("kernel32.dll")
	procGetSystemPowerStatus = monitorKernel32.NewProc("GetSystemPowerStatus")
	procGlobalMemoryStatusEx = monitorKernel32.NewProc("GlobalMemoryStatusEx")
	procGetSystemTimes       = monitorKernel32.NewProc("GetSystemTimes")
	procGetTickCount64       = monitorKernel32.NewProc("GetTickCount64")
	procGetLastInputInfo     = syscall.NewLazyDLL("user32.dll").NewProc("GetLastInputInfo")
)

type lastInputInfo struct {
	Size uint32
	Time uint32
}

// WindowsPresenceMonitor reads the last input on the calling process's session. The controller
// task runs with an interactive token in the user's session, so this is that user's input.
type WindowsPresenceMonitor struct{}

func (WindowsPresenceMonitor) InputIdle() (time.Duration, error) {
	if err := procGetLastInputInfo.Find(); err != nil {
		return 0, err
	}
	info := lastInputInfo{Size: uint32(unsafe.Sizeof(lastInputInfo{}))}
	result, _, callErr := procGetLastInputInfo.Call(uintptr(unsafe.Pointer(&info)))
	if result == 0 {
		return 0, fmt.Errorf("GetLastInputInfo: %w", monitorCallError(callErr))
	}
	now, _, _ := procGetTickCount64.Call()
	return inputIdleSince(uint64(now), info.Time), nil
}

type systemPowerStatus struct {
	ACLineStatus        byte
	BatteryFlag         byte
	BatteryLifePercent  byte
	SystemStatusFlag    byte
	BatteryLifeTime     uint32
	BatteryFullLifeTime uint32
}

type WindowsPowerMonitor struct{}

func (WindowsPowerMonitor) Snapshot(ctx context.Context) (model.PowerSnapshot, error) {
	if err := ctx.Err(); err != nil {
		return model.PowerSnapshot{}, err
	}
	var status systemPowerStatus
	result, _, callErr := procGetSystemPowerStatus.Call(uintptr(unsafe.Pointer(&status)))
	if result == 0 {
		return model.PowerSnapshot{}, fmt.Errorf("GetSystemPowerStatus: %w", monitorCallError(callErr))
	}
	if status.ACLineStatus != 0 && status.ACLineStatus != 1 {
		return model.PowerSnapshot{}, fmt.Errorf("operating system reported unknown AC line status %#x", status.ACLineStatus)
	}
	return model.PowerSnapshot{ACConnected: status.ACLineStatus == 1, ObservedAt: time.Now().UTC()}, nil
}

type memoryStatusEx struct {
	Length                   uint32
	MemoryLoad               uint32
	TotalPhysical            uint64
	AvailablePhysical        uint64
	TotalPageFile            uint64
	AvailablePageFile        uint64
	TotalVirtual             uint64
	AvailableVirtual         uint64
	AvailableExtendedVirtual uint64
}

type filetime struct {
	LowDateTime  uint32
	HighDateTime uint32
}

func (f filetime) ticks() uint64 { return uint64(f.HighDateTime)<<32 | uint64(f.LowDateTime) }

// WindowsResourceMonitor computes CPU utilization from GetSystemTimes deltas
// against the previous reading, falling back to a short sleep only on the
// initial reading or when counters have not advanced yet.
type WindowsResourceMonitor struct {
	mu             sync.Mutex
	SampleInterval time.Duration
	sampler        cpuDeltaSampler
}

func (m *WindowsResourceMonitor) Snapshot(ctx context.Context) (model.ResourceSnapshot, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return model.ResourceSnapshot{}, err
	}
	var memory memoryStatusEx
	memory.Length = uint32(unsafe.Sizeof(memory))
	result, _, callErr := procGlobalMemoryStatusEx.Call(uintptr(unsafe.Pointer(&memory)))
	if result == 0 {
		return model.ResourceSnapshot{}, fmt.Errorf("GlobalMemoryStatusEx: %w", monitorCallError(callErr))
	}
	m.sampler.sampleInterval = m.SampleInterval
	cpu, err := m.sampler.sample(ctx, readSystemTimes)
	if err != nil {
		return model.ResourceSnapshot{}, err
	}
	return model.ResourceSnapshot{
		TotalMemoryBytes:      memory.TotalPhysical,
		AvailableMemoryBytes:  memory.AvailablePhysical,
		CPUUtilizationPercent: cpu,
	}, nil
}

func readSystemTimes() (systemTimes, error) {
	var idle, kernel, user filetime
	result, _, callErr := procGetSystemTimes.Call(
		uintptr(unsafe.Pointer(&idle)),
		uintptr(unsafe.Pointer(&kernel)),
		uintptr(unsafe.Pointer(&user)),
	)
	if result == 0 {
		return systemTimes{}, fmt.Errorf("GetSystemTimes: %w", monitorCallError(callErr))
	}
	return systemTimes{idle: idle.ticks(), kernel: kernel.ticks(), user: user.ticks()}, nil
}

func monitorCallError(err error) error {
	if err == nil || errors.Is(err, syscall.Errno(0)) {
		return errors.New("call Windows API")
	}
	return err
}
