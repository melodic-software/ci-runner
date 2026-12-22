package host

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"testing/synctest"
	"time"

	"github.com/melodic-software/ci-runner/internal/config"
	"github.com/melodic-software/ci-runner/internal/controller"
)

type settlingDesktop struct {
	answeringDesktop
	target   DesktopStatus
	settleAt int
	calls    int
}

func (d *settlingDesktop) Status(context.Context) (DesktopStatus, error) {
	d.calls++
	if d.calls < d.settleAt {
		return DesktopStatusUnknown, errors.New("not settled")
	}
	return d.target, nil
}

func TestDesktopAdapterPollsUntilTheDesktopSettles(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		starting := &settlingDesktop{target: DesktopStatusRunning, settleAt: 3}
		start := time.Now()
		if err := (ControllerDesktopAdapter{Desktop: starting, Docker: &recordingDocker{reachable: true}}).Start(t.Context(), time.Minute); err != nil {
			t.Fatal(err)
		}
		stopping := &settlingDesktop{target: DesktopStatusStopped, settleAt: 2}
		if err := (ControllerDesktopAdapter{Desktop: stopping, Docker: &recordingDocker{}, PollInterval: 5 * time.Second}).Stop(t.Context(), time.Minute); err != nil {
			t.Fatal(err)
		}
		if elapsed := time.Since(start); elapsed != 7*time.Second || starting.calls != 3 || stopping.calls != 2 {
			t.Fatalf("elapsed = %s, start probes = %d, stop probes = %d", elapsed, starting.calls, stopping.calls)
		}
	})
}

func TestDesktopAdapterReportsAnUnsettledDesktop(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		adapter := ControllerDesktopAdapter{Desktop: answeringDesktop{status: DesktopStatusUnknown}, Docker: &recordingDocker{}}
		startErr := adapter.Start(t.Context(), 1500*time.Millisecond)
		if !errors.Is(startErr, context.DeadlineExceeded) || startErr.Error() != "Docker Desktop did not become ready: context deadline exceeded" {
			t.Errorf("start error = %v", startErr)
		}
		stopErr := adapter.Stop(t.Context(), 1500*time.Millisecond)
		if !errors.Is(stopErr, context.DeadlineExceeded) || stopErr.Error() != "Docker Desktop did not stop cleanly: context deadline exceeded" {
			t.Errorf("stop error = %v", stopErr)
		}
	})
}

func TestCPUDeltaSamplerStopsWaitingOnCancellation(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	reads := 0
	sampler := cpuDeltaSampler{sampleInterval: time.Hour}
	_, err := sampler.sample(ctx, func() (systemTimes, error) { reads++; return systemTimes{}, nil })
	if err != context.Canceled || reads != 1 || sampler.hasLast {
		t.Fatalf("error = %v, reads = %d, hasLast = %t", err, reads, sampler.hasLast)
	}
}

type listingDocker struct {
	recordingDocker
	containers []Container
	err        error
}

func (d *listingDocker) Containers(context.Context) ([]Container, error) { return d.containers, d.err }

func TestInventorySplitsManagedContainersAndReportsAFailedListing(t *testing.T) {
	t.Parallel()
	managed, other := Container{ID: "ci", Managed: true}, Container{ID: "other"}
	docker := &listingDocker{recordingDocker: recordingDocker{reachable: true}, containers: []Container{other, managed}}
	manager := GamingManager{Desktop: answeringDesktop{status: DesktopStatusRunning}, Docker: docker, WSL: &recordingWSL{running: []string{"ubuntu"}}}
	want := GamingInventory{
		DesktopStatus: DesktopStatusRunning, DockerReachable: true, CIContainers: []Container{managed},
		NonCIContainers: []Container{other}, RunningDistributions: []string{"ubuntu"},
	}
	if got := manager.Inventory(t.Context()); !reflect.DeepEqual(got, want) {
		t.Errorf("inventory = %+v, want %+v", got, want)
	}
	docker.err = errors.New("listing failed")
	want.CIContainers, want.NonCIContainers = nil, nil
	want.Problems = []string{"Docker container inventory: listing failed"}
	if got := manager.Inventory(t.Context()); !reflect.DeepEqual(got, want) {
		t.Errorf("inventory after failed listing = %+v, want %+v", got, want)
	}
}

func TestJSONLogSinkRecoversAfterRotationFailsToCloseTheOldFile(t *testing.T) {
	t.Parallel()
	directory := filepath.Join(t.TempDir(), "controller")
	sink, err := NewJSONLogSink(directory, config.LogClass{
		MaxFileSize: 1, Retention: config.Duration{Duration: time.Hour}, TotalCap: config.ByteSize(64 << 10),
	}, time.Hour, &logACL{})
	if err != nil {
		t.Fatal(err)
	}
	sink.mu.Lock()
	failed := false
	sink.syncFile = func(*os.File) error {
		if failed {
			return nil
		}
		failed = true
		return errors.New("disk")
	}
	sink.mu.Unlock()
	event := controller.LogEvent{Code: "event"}
	if err := sink.Write(t.Context(), event); err != nil {
		t.Fatal(err)
	}
	if err := sink.Write(t.Context(), event); err == nil || err.Error() != "close rotated controller log: sync controller log: disk" {
		t.Errorf("rotation error = %v", err)
	}
	if err := errors.Join(sink.Write(t.Context(), event), sink.Close()); err != nil {
		t.Fatal(err)
	}
	if err := sink.Write(t.Context(), event); err == nil || err.Error() != "controller log sink is closed" {
		t.Errorf("write after close error = %v", err)
	}
	entries, err := os.ReadDir(directory)
	if err != nil || len(entries) != 2 {
		t.Fatalf("log files = %d, error = %v, want 2 files", len(entries), err)
	}
}
