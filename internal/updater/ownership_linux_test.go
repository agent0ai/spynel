package updater

import (
	"bufio"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// Keep the kernel image path unchanged but give the supervisor its own
// registry and filesystem view, as when a host sees a container's PID.
func TestForeignNPMSupervisor(t *testing.T) {
	if jail := os.Getenv("SPYNEL_TEST_PACKAGE_JAIL"); jail != "" {
		manager := &Manager{PackageRoot: npmRootFromExecutable(os.Args[0]), CoordinatedUpdates: true}
		if _, err := manager.RegisterSupervisor(); err != nil {
			t.Fatal(err)
		}
		if err := syscall.Chroot(jail); err == syscall.EPERM {
			fmt.Println("unsupported")
			return
		} else if err != nil {
			t.Fatal(err)
		}
		if err := os.Chdir("/"); err != nil {
			t.Fatal(err)
		}
		fmt.Println("ready")
		time.Sleep(time.Minute)
		return
	}
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	jail, root := t.TempDir(), filepath.Join(t.TempDir(), "spynel")
	image := filepath.Join(root, "npm/vendor/spynel")
	for _, dir := range []string{filepath.Dir(image), filepath.Join(jail, root)} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	data, err := os.ReadFile(os.Args[0])
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(image, data, 0700); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(image, "-test.run=^TestForeignNPMSupervisor$")
	cmd.Env = append(os.Environ(), "SPYNEL_TEST_PACKAGE_JAIL="+jail, "XDG_CONFIG_HOME="+t.TempDir())
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { cmd.Process.Kill(); cmd.Wait() }()
	line, _ := bufio.NewReader(out).ReadString('\n')
	if line == "unsupported\n" {
		t.Skip("requires CAP_SYS_CHROOT")
	}
	if line != "ready\n" {
		t.Fatal(line)
	}
	records, err := collectProcessRecords([]int{cmd.Process.Pid})
	if err != nil || len(records) != 1 || records[0].Generation != "" || records[0].Executable != image {
		t.Fatalf("missing unregistered supervisor: %v", err)
	}
	manager := &Manager{PackageRoot: root, CoordinatedUpdates: true}
	if err := manager.CheckRestartableFor(0); err != nil {
		t.Fatal(err)
	}
	// Even a matching local registration must not select a foreign worker
	// for a socket request or a foreign supervisor for a restart signal.
	record := records[0]
	record.Installation, record.Generation, record.StartTime = root, strings.Repeat("a", 32), record.start
	dir, err := processDirectory()
	if err != nil {
		t.Fatal(err)
	}
	for _, worker := range []bool{true, false} {
		record.HarnessWorker, record.Supervisor = worker, !worker
		data, err := record.registryJSON()
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("%d.json", record.PID)), data, 0600); err != nil {
			t.Fatal(err)
		}
		if worker {
			guard, err := manager.BeginWorkerUpdate(t.Context(), 0)
			if err != nil {
				t.Fatal(err)
			}
			guard.Close()
		} else if count, err := manager.RestartInstances(t.Context(), "2.0.0"); err != nil || count != 0 {
			t.Fatalf("foreign restart: %d, %v", count, err)
		}
	}
	if err := os.Remove(filepath.Join(jail, root)); err != nil {
		t.Fatal(err)
	}
	if err := manager.CheckRestartable(); err == nil || !strings.Contains(err.Error(), "npm package") {
		t.Fatalf("missing package not fenced: %v", err)
	}
}

func TestNPMPackageIdentity(t *testing.T) {
	root := t.TempDir()
	if same, err := comparePackageDirs(root, "/proc/self/root"); err != nil || !same {
		t.Fatalf("shared package: %v", err)
	}
	view := t.TempDir()
	other := filepath.Join(view, root)
	if err := os.MkdirAll(other, 0700); err != nil {
		t.Fatal(err)
	}
	if same, err := comparePackageDirs(root, view); err != nil || same {
		t.Fatalf("different package: %v", err)
	}
	if err := os.Remove(other); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(root, other); err != nil {
		t.Fatal(err)
	}
	if _, err := comparePackageDirs(root, view); err == nil {
		t.Fatal("absolute symlink escaped process root")
	}
	record := ProcessRegistration{PID: os.Getpid(), start: "changed"}
	if _, err := sameNPMPackage(root, record); err == nil || !strings.Contains(err.Error(), "start time changed") {
		t.Fatalf("unstable owner: %v", err)
	}
}
