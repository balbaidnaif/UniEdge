package vmm

import (
	"os"
	"os/exec"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/balbaidnaif/uniedge-agent/internal/config"
)

func TestBuildArgvMatchesCLAUDEmd(t *testing.T) {
	inst := config.Instance{InstanceID: "httpbingo-a3f2", HostPort: 8080}
	got := buildArgv(inst, "/home/ubuntu/uniedge-cache/httpbingo_v1.0", 64, "/bin/go-httpbin")
	want := []string{
		"-kernel", "/home/ubuntu/uniedge-cache/httpbingo_v1.0",
		"-append", "/bin/go-httpbin",
		"-cpu", "qemu64,+pdpe1gb,+rdrand,+rdseed,-vmx,-svm",
		"-m", "64M",
		"-netdev", "user,id=net0,hostfwd=tcp::8080-:8080",
		"-device", "virtio-net-pci,netdev=net0",
		"-serial", "stdio",
		"-nographic",
		"-nodefaults",
		"-no-reboot",
		"-vga", "none",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("argv mismatch:\n got: %v\nwant: %v", got, want)
	}
}

// Regression guard: Unikraft x86_64 paging requires the pdpe1gb CPU feature.
// Under TCG (no KVM) it must be added explicitly — qemu64's default omits it.
func TestBuildArgvHasPdpe1gb(t *testing.T) {
	argv := buildArgv(config.Instance{HostPort: 9000}, "/abs/k", 64, "/app")
	for i, a := range argv {
		if a == "-cpu" && i+1 < len(argv) && strings.Contains(argv[i+1], "+pdpe1gb") {
			return
		}
	}
	t.Fatalf("argv missing -cpu ...+pdpe1gb; the unikernel will panic in paging init. argv=%v", argv)
}

// Regression guard: -nodefaults suppresses the default serial device, so we
// need -serial stdio explicitly to capture kernel output to our log file.
func TestBuildArgvHasSerialStdio(t *testing.T) {
	argv := buildArgv(config.Instance{HostPort: 9000}, "/abs/k", 64, "/app")
	for i, a := range argv {
		if a == "-serial" && i+1 < len(argv) && argv[i+1] == "stdio" {
			return
		}
	}
	t.Fatalf("argv missing -serial stdio; kernel log will be empty. argv=%v", argv)
}

func TestBuildArgvNoKVMFlags(t *testing.T) {
	// CLAUDE.md forbids -enable-kvm and -cpu host. The -cpu flag itself is
	// required (for +pdpe1gb under TCG) — only the value "host" is banned.
	argv := buildArgv(config.Instance{HostPort: 9000}, "/abs/path", 64, "/bin/x")
	for i, a := range argv {
		if a == "-enable-kvm" {
			t.Errorf("argv contains forbidden flag -enable-kvm at index %d", i)
		}
		if a == "-cpu" && i+1 < len(argv) {
			cpuVal := argv[i+1]
			if cpuVal == "host" {
				t.Errorf("argv contains forbidden -cpu host at index %d", i)
			}
			if strings.Contains(cpuVal, "host") {
				t.Errorf("argv -cpu value %q mentions 'host'; suspicious", cpuVal)
			}
		}
	}
}

func TestBuildArgvHostPortInHostfwd(t *testing.T) {
	inst := config.Instance{InstanceID: "x", HostPort: 8137}
	argv := buildArgv(inst, "/abs/k", 64, "/app")
	found := false
	for i, a := range argv {
		if a == "-netdev" && i+1 < len(argv) {
			if argv[i+1] == "user,id=net0,hostfwd=tcp::8137-:8080" {
				found = true
			}
		}
	}
	if !found {
		t.Fatalf("expected hostfwd with port 8137 mapped to guest 8080; argv=%v", argv)
	}
}

func TestBootRejectsRelativePath(t *testing.T) {
	v, err := New(t.TempDir())
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	inst := config.Instance{InstanceID: "x", HostPort: 8080}
	_, err = v.Boot(inst, "relative/path", 64, "/app")
	if err == nil {
		t.Fatal("expected error for relative path")
	}
}

func TestBootRejectsEmptyInstanceID(t *testing.T) {
	v, _ := New(t.TempDir())
	_, err := v.Boot(config.Instance{HostPort: 8080}, "/tmp/notexist", 64, "/app")
	if err == nil {
		t.Fatal("expected error for empty instance_id")
	}
}

func TestBootRejectsMissingImage(t *testing.T) {
	v, _ := New(t.TempDir())
	inst := config.Instance{InstanceID: "x", HostPort: 8080}
	_, err := v.Boot(inst, "/nonexistent/kernel", 64, "/app")
	if err == nil {
		t.Fatal("expected error for missing image")
	}
}

func TestIsRunningOnSelf(t *testing.T) {
	v := &VMM{}
	if !v.IsRunning(os.Getpid()) {
		t.Fatal("IsRunning should be true for current process")
	}
}

func TestIsRunningOnBogusPID(t *testing.T) {
	v := &VMM{}
	if v.IsRunning(0) {
		t.Error("pid 0 should not be running")
	}
	if v.IsRunning(-1) {
		t.Error("pid -1 should not be running")
	}
	// 2147483646 is max pid-1 on most systems; effectively never present
	if v.IsRunning(2147483646) {
		t.Error("max-int pid should not be running")
	}
}

func TestShutdownSIGTERMPath(t *testing.T) {
	// Use /bin/sleep as a cooperative SIGTERM responder.
	cmd := exec.Command("/bin/sleep", "60")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start sleep: %v", err)
	}
	pid := cmd.Process.Pid
	v := &VMM{}
	if !v.IsRunning(pid) {
		t.Fatal("sleep should be running")
	}
	start := time.Now()
	if err := v.Shutdown(cmd); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	elapsed := time.Since(start)
	if v.IsRunning(pid) {
		t.Error("sleep still running after Shutdown")
	}
	if elapsed > 2500*time.Millisecond {
		t.Errorf("SIGTERM-respecting process took too long: %v", elapsed)
	}
}

func TestShutdownSIGKILLFallback(t *testing.T) {
	// A shell that traps SIGTERM forces us into the SIGKILL path.
	// The trailing `:` (no-op) blocks dash's exec optimization so the shell
	// process itself stays alive and keeps its trap handler installed.
	cmd := exec.Command("/bin/sh", "-c", "trap '' TERM; sleep 30; :")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start sh: %v", err)
	}
	pid := cmd.Process.Pid
	v := &VMM{}
	time.Sleep(100 * time.Millisecond) // let the shell install its trap
	t.Logf("pre-signal: IsRunning(%d)=%v", pid, v.IsRunning(pid))
	start := time.Now()
	if err := v.Shutdown(cmd); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	elapsed := time.Since(start)
	t.Logf("Shutdown took %v", elapsed)
	if v.IsRunning(pid) {
		t.Error("sh still running after Shutdown SIGKILL fallback")
	}
	if elapsed < 1500*time.Millisecond {
		t.Errorf("expected ≥1.5s for SIGTERM grace window, got %v — trap may not be active", elapsed)
	}
}

func TestShutdownNilCmd(t *testing.T) {
	v := &VMM{}
	if err := v.Shutdown(nil); err == nil {
		t.Error("expected error for nil cmd")
	}
}

func TestNewCreatesLogDir(t *testing.T) {
	base := t.TempDir()
	nested := base + "/a/b/c"
	if _, err := New(nested); err != nil {
		t.Fatalf("New: %v", err)
	}
	info, err := os.Stat(nested)
	if err != nil || !info.IsDir() {
		t.Fatalf("log dir not created: %v", err)
	}
}
