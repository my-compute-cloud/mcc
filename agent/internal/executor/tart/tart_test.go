package tart

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/my-compute-cloud/mcc/agent/internal/executor"
	"github.com/my-compute-cloud/mcc/agent/internal/protocol"
)

// stubTart writes a fake tart that logs its arguments and keeps a list of VMs in a file.
func stubTart(t *testing.T) (*Tart, string) {
	dir := t.TempDir()
	logf := filepath.Join(dir, "calls")
	vms := filepath.Join(dir, "vms")
	_ = os.WriteFile(vms, nil, 0o644)
	script := `#!/bin/bash
echo "$*" >> "` + logf + `"
VMS="` + vms + `"
case "$1" in
  get) echo '{"Disk":50,"CPU":4,"Memory":8192,"OS":"darwin"}' ;;
  fqn) echo "$2@sha256:$(cat "` + dir + `/digest" 2>/dev/null)" ;;
  list)
    [ -e "` + dir + `/list-fails" ] && { echo "tart is busy" >&2; exit 1; }
    printf '['; sep=''; while read -r n; do
      [ -n "$n" ] || continue
      run=false; [ -e "` + dir + `/running/$n" ] && run=true
      acc=$(cat "` + dir + `/accessed/$n" 2>/dev/null)
      printf '%s{"Name":"%s","Source":"local","Running":%s,"Size":7,"Disk":50%s}' "$sep" "$n" "$run" "${acc:+,\"Accessed\":\"$acc\"}"; sep=','
    done < "$VMS"; printf ']\n' ;;
  clone) echo "$3" >> "$VMS" ;;
  delete) grep -vx "$2" "$VMS" > "$VMS.tmp"; mv "$VMS.tmp" "$VMS" ;;
  rename) grep -vx "$2" "$VMS" > "$VMS.tmp"; echo "$3" >> "$VMS.tmp"; mv "$VMS.tmp" "$VMS" ;;
  run) sleep 30 ;;
  exec)
    case "$*" in
      *xcode-select*)
        cat > /dev/null
        case "$*" in *"downloadComponent MetalToolchain"*) [ -e "` + dir + `/metal-fails" ] && { echo "the Metal Toolchain was downloaded but did not start working in 5 minutes"; exit 1; } ;; esac
        exit 0 ;;
      *"docker pull"*) cat > "` + dir + `/preloaded"; exit 0 ;;
      *"kill -0"*) exit "$(cat "` + dir + `/check" 2>/dev/null || echo 0)" ;;
      *hang-forever*) exec sleep 300 ;;
      *sleep-a-while*) sleep 0.5; exit 0 ;;
    esac
    if [ "$2" = "-i" ]; then read -r line; echo "stdin:$line"; echo "Running job: build"; exit 3; fi ;;
esac
exit 0
`
	bin := filepath.Join(dir, "tart")
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	tt := New(slog.New(slog.NewTextHandler(io.Discard, nil)))
	tt.Bin = bin
	tt.BootTimeout = 5 * time.Second
	return tt, logf
}

// pidFileRe is the file a command run by Exec writes its process id to, which differs each time.
var pidFileRe = regexp.MustCompile(regexp.QuoteMeta(execPIDDir) + `/[0-9]+-[0-9]+`)

// calls is what the fake tart was asked, with each command's process id file as PIDFILE.
func calls(t *testing.T, logf string) []string {
	b, _ := os.ReadFile(logf)
	var out []string
	for _, l := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		if !strings.HasPrefix(l, "list") {
			out = append(out, pidFileRe.ReplaceAllString(l, "PIDFILE"))
		}
	}
	return out
}

// execOf is how a command Exec runs appears among the calls.
func execOf(vm, script string, stdin bool) string {
	i := ""
	if stdin {
		i = "-i "
	}
	return "exec " + i + vm + " /bin/bash -c " + execWrapper + " mcc-exec " + script
}

func TestLifecycleCommands(t *testing.T) {
	tt, logf := stubTart(t)
	ctx := context.Background()
	img := protocol.ImageSpec{Name: "seq", Source: "ghcr.io/cirruslabs/macos-sequoia-base:latest", Platform: "darwin"}
	base := BaseName(img.Source)

	if tt.Ready(ctx, img) {
		t.Fatal("ready before prepare")
	}
	if err := tt.Prepare(ctx, img); err != nil {
		t.Fatal(err)
	}
	if !tt.Ready(ctx, img) {
		t.Fatal("not ready after prepare")
	}
	h, err := tt.Start(ctx, "a1", img, executor.StartOptions{
		Resources:      executor.Resources{CPUs: 4, MemoryMB: 8192, DiskGB: 120},
		IsolateNetwork: true,
		SharedDirs: map[string]executor.SharedDir{
			"mcc-runner": {Path: "/runner/2.330.0"},
			"mcc-cache":  {Path: "/caches/acme", Writable: true},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	code, err := tt.Exec(ctx, h, executor.Command{Script: "echo hi", Stdin: strings.NewReader("jit\n"), Output: &out})
	if err != nil || code != 3 || !strings.Contains(out.String(), "stdin:jit") {
		t.Fatalf("exec: code=%d err=%v out=%q", code, err, out.String())
	}
	// What the VM was given is what Tart says once it is sized.
	if m, ok := tt.Machine(h); !ok || m != (executor.Machine{OS: "darwin", CPUs: 4, MemoryMB: 8192}) {
		t.Fatalf("machine: %+v %v", m, ok)
	}
	listed, _ := tt.List(ctx)
	if len(listed) != 1 || listed[0].AssignmentID != "a1" {
		t.Fatalf("list: %+v", listed)
	}
	if err := tt.Stop(ctx, h); err != nil {
		t.Fatal(err)
	}
	if listed, _ := tt.List(ctx); len(listed) != 0 {
		t.Fatalf("VM not deleted: %+v", listed)
	}
	if _, ok := tt.Machine(h); ok {
		t.Fatal("a stopped VM still has a machine")
	}

	want := []string{
		"pull " + img.Source,
		"delete " + base + "-next",
		"clone " + img.Source + " " + base + "-next",
		"rename " + base + "-next " + base,
		"fqn " + img.Source,
		"clone " + base + " mcc-a1",
		"get mcc-a1 --format json",
		"set mcc-a1 --cpu 4 --memory 8192 --disk-size 120 --random-mac",
		"get mcc-a1 --format json",
		"run mcc-a1 --no-graphics --net-softnet --dir=mcc-cache:/caches/acme --dir=mcc-runner:/runner/2.330.0:ro",
		execOf("mcc-a1", "echo hi", true) + " PIDFILE",
		"stop mcc-a1 --timeout 15",
		"delete mcc-a1",
	}
	// `tart run` stays running in the background, so the guest-agent probe (`exec … true`) can be
	// logged before it; the probe's position is not part of the contract, only that it happened.
	var got []string
	probes := 0
	for _, c := range calls(t, logf) {
		if c == "exec mcc-a1 true" {
			probes++
			continue
		}
		got = append(got, c)
	}
	if probes == 0 {
		t.Fatal("Start did not wait for the guest agent")
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("calls:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func TestRefreshReplacesBase(t *testing.T) {
	tt, logf := stubTart(t)
	ctx := context.Background()
	img := protocol.ImageSpec{Name: "seq", Source: "ghcr.io/x:latest"}
	_ = tt.Prepare(ctx, img)
	if err := tt.Refresh(ctx, img); err != nil {
		t.Fatal(err)
	}
	if !tt.Ready(ctx, img) {
		t.Fatal("base missing after refresh")
	}
	got := strings.Join(calls(t, logf), "\n")
	base := BaseName(img.Source)
	if !strings.Contains(got, "rename "+base+"-next "+base) {
		t.Fatalf("calls: %s", got)
	}
}

func TestTheAgentsOwnVMsAreNeverImages(t *testing.T) {
	tt, logf := stubTart(t)
	ctx := context.Background()
	// Another job's VM, and the base of another image, both already on the host.
	for _, name := range []string{"mcc-other", BaseName("ghcr.io/x:latest"), "MCC-other"} {
		if _, err := tt.run(ctx, "clone", "anything", name); err != nil {
			t.Fatal(err)
		}
	}
	_ = os.WriteFile(logf, nil, 0o644)
	for _, name := range []string{"mcc-other", BaseName("ghcr.io/x:latest"), "MCC-other", "mcc-not-made-yet"} {
		img := protocol.ImageSpec{Name: "theirs", Source: name}
		if err := tt.Prepare(ctx, img); err == nil || !strings.Contains(err.Error(), "own VMs") {
			t.Fatalf("%s: prepare: %v", name, err)
		}
		if err := tt.Refresh(ctx, img); err == nil {
			t.Fatalf("%s: refreshed", name)
		}
		if tt.Ready(ctx, img) {
			t.Fatalf("%s: ready", name)
		}
		if _, err := tt.Start(ctx, "a1", img, executor.StartOptions{}); err == nil {
			t.Fatalf("%s: started", name)
		}
	}
	if got := calls(t, logf); len(got) != 1 || got[0] != "" {
		t.Fatalf("tart was asked for something: %q", got)
	}
}

// The owner's own VMs live beside the agent's and may be named anything, including like a
// job's. The agent cleans up what it made, by its own record, and nothing else.
func TestOnlyVMsTheAgentMadeAreItsToDelete(t *testing.T) {
	tt, logf := stubTart(t)
	tt.Dir = t.TempDir()
	ctx := context.Background()
	image := protocol.ImageSpec{Name: "sequoia", Source: "ghcr.io/x/y"}
	if err := tt.Prepare(ctx, image); err != nil {
		t.Fatal(err)
	}
	theirs := []string{"mcc-image-tahoe", "mcc-kvm-host", "mcc-job1", "someone-elses-vm"}
	for _, name := range theirs {
		_, _ = tt.run(ctx, "clone", "x", name)
	}
	if l, _ := tt.List(ctx); len(l) != 0 {
		t.Fatalf("VMs the agent did not make were listed as its leftovers: %+v", l)
	}
	// Even asked directly, it does not touch one.
	if err := tt.Stop(ctx, executor.Handle{AssignmentID: "kvm-host", Name: "mcc-kvm-host"}); err != nil {
		t.Fatal(err)
	}
	// And it will not take one over by starting a job of the same name.
	if _, err := tt.Start(ctx, "job1", image, executor.StartOptions{}); err == nil {
		t.Fatal("started a job over a VM that was already there")
	}

	h, err := tt.Start(ctx, "job2", image, executor.StartOptions{})
	if err != nil {
		t.Fatal(err)
	}
	// A new agent, after a crash, finds the one it made, from the record on disk.
	again, _ := stubTart(t)
	again.Bin, again.Dir = tt.Bin, tt.Dir
	l, _ := again.List(ctx)
	if len(l) != 1 || l[0] != h {
		t.Fatalf("leftovers: %+v", l)
	}
	if err := again.Stop(ctx, l[0]); err != nil {
		t.Fatal(err)
	}
	if l, _ := again.List(ctx); len(l) != 0 {
		t.Fatalf("still listed after cleanup: %+v", l)
	}
	for _, c := range calls(t, logf) {
		for _, name := range theirs {
			if c == "delete "+name || strings.HasPrefix(c, "stop "+name) {
				t.Fatalf("the agent ran %q on a VM it did not make", c)
			}
		}
	}
	for _, name := range theirs {
		if !again.exists(ctx, name) {
			t.Fatalf("%s is gone", name)
		}
	}
}

// A VM the agent made and someone else deleted is forgotten, not chased.
func TestARecordWithoutItsVMIsDropped(t *testing.T) {
	tt, _ := stubTart(t)
	tt.Dir = t.TempDir()
	ctx := context.Background()
	if err := tt.record("mcc-gone"); err != nil {
		t.Fatal(err)
	}
	if l, _ := tt.List(ctx); len(l) != 0 || tt.isRecorded("mcc-gone") {
		t.Fatalf("%+v", l)
	}
}

func TestDiskIsNotShrunk(t *testing.T) {
	tt, logf := stubTart(t)
	ctx := context.Background()
	img := protocol.ImageSpec{Name: "seq", Source: "ghcr.io/x:latest"}
	_ = tt.Prepare(ctx, img)
	// The stub's VMs have 50 GB disks.
	h, err := tt.Start(ctx, "small", img, executor.StartOptions{Resources: executor.Resources{DiskGB: 40}})
	if err != nil {
		t.Fatal(err)
	}
	_ = tt.Stop(ctx, h)
	if got := strings.Join(calls(t, logf), "\n"); strings.Contains(got, "--disk-size") {
		t.Fatalf("asked Tart for a smaller disk:\n%s", got)
	}
}

func TestALinuxVMWithSwapGetsALargerDiskAndASwapFile(t *testing.T) {
	tt, logf := stubTart(t)
	ctx := context.Background()
	for _, c := range []struct {
		platform, want string
		disk           bool
	}{{"linux", "--disk-size 59", true}, {"darwin", "--disk-size", false}} {
		img := protocol.ImageSpec{Name: c.platform, Source: "ghcr.io/x:" + c.platform, Platform: c.platform}
		if err := tt.Prepare(ctx, img); err != nil {
			t.Fatal(err)
		}
		before := len(calls(t, logf))
		// The stub's VMs have 50 GB disks.
		h, err := tt.Start(ctx, "swap-"+c.platform, img, executor.StartOptions{Resources: executor.Resources{CPUs: 8, MemoryMB: 16384, SwapMB: 8192}})
		if err != nil {
			t.Fatal(err)
		}
		_ = tt.Stop(ctx, h)
		got := strings.Join(calls(t, logf)[before:], "\n")
		if strings.Contains(got, c.want) != c.disk || strings.Contains(got, "swapon") != c.disk {
			t.Errorf("%s: swap in the guest should be %v:\n%s", c.platform, c.disk, got)
		}
	}
}

func TestRefreshKeepsBaseWhenImageUnchanged(t *testing.T) {
	tt, logf := stubTart(t)
	ctx := context.Background()
	digest := filepath.Join(filepath.Dir(logf), "digest")
	_ = os.WriteFile(digest, []byte("one"), 0o644)
	img := protocol.ImageSpec{Name: "seq", Source: "ghcr.io/x:latest"}
	_ = tt.Prepare(ctx, img)
	before := len(calls(t, logf))
	if err := tt.Refresh(ctx, img); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(calls(t, logf)[before:], "\n"); strings.Contains(got, "clone") {
		t.Fatalf("rebuilt the base although the image had not changed:\n%s", got)
	}
	_ = os.WriteFile(digest, []byte("two"), 0o644)
	before = len(calls(t, logf))
	if err := tt.Refresh(ctx, img); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(calls(t, logf)[before:], "\n"); !strings.Contains(got, "rename "+BaseName(img.Source)+"-next") {
		t.Fatalf("did not rebuild the base for a new image:\n%s", got)
	}
}

// fakeXcode makes a directory that looks enough like an Xcode.app to be accepted.
func fakeXcode(t *testing.T, build string) string {
	app := filepath.Join(t.TempDir(), "Xcode.app")
	if err := os.MkdirAll(filepath.Join(app, "Contents", "Developer"), 0o755); err != nil {
		t.Fatal(err)
	}
	plist := `<plist version="1.0"><dict><key>CFBundleShortVersionString</key><string>27.2</string>
	<key>ProductBuildVersion</key>
	<string>` + build + `</string></dict></plist>`
	if err := os.WriteFile(filepath.Join(app, "Contents", "version.plist"), []byte(plist), 0o644); err != nil {
		t.Fatal(err)
	}
	return app
}

func TestXcodeIsCopiedIntoTheBaseOnce(t *testing.T) {
	tt, logf := stubTart(t)
	ctx := context.Background()
	tt.Xcode = fakeXcode(t, "27B52")
	tt.MetalToolchain = true
	img := protocol.ImageSpec{Name: "tahoe", Source: "ghcr.io/x:tahoe", Platform: "darwin"}
	plain := BaseName(img.Source)
	// A base from before the owner asked for Xcode.
	_, _ = tt.run(ctx, "clone", "x", plain)

	if tt.Ready(ctx, img) {
		t.Fatal("a base without Xcode counted as ready")
	}
	if err := tt.Prepare(ctx, img); err != nil {
		t.Fatal(err)
	}
	base, _ := tt.base(ctx, img)
	if base == plain || !tt.Ready(ctx, img) {
		t.Fatalf("base %q", base)
	}
	got := strings.Join(calls(t, logf), "\n")
	for _, want := range []string{
		"set " + base + "-next --disk-size 58", // 50, an empty Xcode rounded up to 1, 5 spare, 2 for Metal
		"run " + base + "-next --no-graphics",
		execOf(base+"-next", "set -euo pipefail", true),
		"xcodebuild -runFirstLaunch",
		"xcodebuild -downloadComponent MetalToolchain",
		"xcrun -sdk macosx metal --version",
		"stop " + base + "-next --timeout 60",
		"rename " + base + "-next " + base,
		"delete " + plain,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
	if strings.Index(got, "stop "+base+"-next") > strings.Index(got, "rename "+base+"-next") {
		t.Error("the base was put in place while its VM was still running")
	}

	// Jobs clone the base with Xcode; a second prepare does nothing.
	before := len(calls(t, logf))
	_ = tt.Prepare(ctx, img)
	if len(calls(t, logf)) != before {
		t.Error("prepared again")
	}

	// A new Xcode on the host means a new base.
	tt.Xcode = fakeXcode(t, "27C10")
	tt.xcode = xcodeInfo{}
	if tt.Ready(ctx, img) {
		t.Fatal("the base with the old Xcode counted as ready")
	}

	// Linux images are left alone.
	if b, _ := tt.base(ctx, protocol.ImageSpec{Source: "ghcr.io/x:linux", Platform: "linux"}); b != BaseName("ghcr.io/x:linux") {
		t.Errorf("linux base %q", b)
	}
}

// A host that opts out of the Metal Toolchain neither downloads it nor gives up the bases it
// made before the toolchain was added; one that has it gets a base of its own.
func TestMetalToolchainCanBeLeftOut(t *testing.T) {
	tt, logf := stubTart(t)
	ctx := context.Background()
	tt.Xcode = fakeXcode(t, "27B52")
	img := protocol.ImageSpec{Name: "tahoe", Source: "ghcr.io/x:tahoe", Platform: "darwin"}
	without, _ := tt.base(ctx, img)
	// The name a base with Xcode had before the Metal Toolchain was added: unchanged.
	h := sha256.Sum256([]byte(tt.Xcode + "\n27B52"))
	if want := BaseName(img.Source) + "-x" + hex.EncodeToString(h[:])[:8]; without != want {
		t.Errorf("base without the Metal Toolchain %q, was %q", without, want)
	}
	if err := tt.Prepare(ctx, img); err != nil {
		t.Fatal(err)
	}
	got := strings.Join(calls(t, logf), "\n")
	if strings.Contains(got, "MetalToolchain") {
		t.Errorf("downloaded the Metal Toolchain although the host opted out:\n%s", got)
	}
	if !strings.Contains(got, "--disk-size 56") {
		t.Errorf("disk grown for the Metal Toolchain although it is left out:\n%s", got)
	}

	tt.MetalToolchain = true
	with, _ := tt.base(ctx, img)
	if with == without || tt.Ready(ctx, img) {
		t.Fatalf("a base without the Metal Toolchain (%q) counted as one with it (%q)", without, with)
	}
}

func TestMetalToolchainFailureFailsPrepare(t *testing.T) {
	tt, logf := stubTart(t)
	ctx := context.Background()
	tt.Xcode = fakeXcode(t, "27B52")
	tt.MetalToolchain = true
	if err := os.WriteFile(filepath.Join(filepath.Dir(logf), "metal-fails"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	img := protocol.ImageSpec{Name: "tahoe", Source: "ghcr.io/x:tahoe", Platform: "darwin"}
	err := tt.Prepare(ctx, img)
	if err == nil || !strings.Contains(err.Error(), "Metal Toolchain") {
		t.Fatalf("err = %v", err)
	}
	if tt.Ready(ctx, img) {
		t.Error("a base whose Metal Toolchain failed counted as ready")
	}
	base, _ := tt.base(ctx, img)
	if got := strings.Join(calls(t, logf), "\n"); !strings.Contains(got, "delete "+base+"-next") || strings.Contains(got, "rename "+base+"-next") {
		t.Errorf("the failed base was not thrown away:\n%s", got)
	}
}

func TestMissingXcodeFailsPrepare(t *testing.T) {
	tt, _ := stubTart(t)
	tt.Xcode = "/nowhere/Xcode.app"
	err := tt.Prepare(context.Background(), protocol.ImageSpec{Name: "tahoe", Source: "ghcr.io/x:tahoe"})
	if err == nil || !strings.Contains(err.Error(), "/nowhere/Xcode.app") {
		t.Fatalf("err = %v", err)
	}
}

func TestContainerImagesArePulledIntoLinuxBases(t *testing.T) {
	tt, logf := stubTart(t)
	ctx := context.Background()
	tt.Preload = []string{"redis:8", "mysql:8.4"}
	linux := protocol.ImageSpec{Name: "ubuntu", Source: "ghcr.io/x:ubuntu", Platform: "linux"}
	if err := tt.Prepare(ctx, linux); err != nil {
		t.Fatal(err)
	}
	base, _ := tt.base(ctx, linux)
	if base == BaseName(linux.Source) || !tt.Ready(ctx, linux) {
		t.Fatalf("base %q", base)
	}
	got := strings.Join(calls(t, logf), "\n")
	if strings.Index(got, "stop "+base+"-next") > strings.Index(got, "rename "+base+"-next") {
		t.Errorf("the base was put in place while its VM was still running:\n%s", got)
	}
	// The references reach the guest on standard input, not in a command line.
	refs, _ := os.ReadFile(filepath.Join(filepath.Dir(logf), "preloaded"))
	if string(refs) != "redis:8\nmysql:8.4\n" {
		t.Errorf("the guest was given %q", refs)
	}
	if strings.Contains(got, "mysql:8.4") {
		t.Errorf("an image reference appeared in a command:\n%s", got)
	}

	// The order of the list does not matter; its contents do.
	tt.Preload = []string{"mysql:8.4", "redis:8"}
	if !tt.Ready(ctx, linux) {
		t.Error("reordering the list made a new base")
	}
	tt.Preload = []string{"mysql:8.4"}
	if tt.Ready(ctx, linux) {
		t.Error("a base with another list counted as ready")
	}

	// macOS images are left alone.
	mac := protocol.ImageSpec{Name: "tahoe", Source: "ghcr.io/x:tahoe", Platform: "darwin"}
	if b, _ := tt.base(ctx, mac); b != BaseName(mac.Source) {
		t.Errorf("macOS base %q", b)
	}

	// A refresh pulls the container images again even when the VM image has not changed.
	tt.Preload = []string{"redis:8", "mysql:8.4"}
	before := len(calls(t, logf))
	if err := tt.Refresh(ctx, linux); err != nil {
		t.Fatal(err)
	}
	if again := strings.Join(calls(t, logf)[before:], "\n"); !strings.Contains(again, "rename "+base+"-next") {
		t.Errorf("refresh did not rebuild the base:\n%s", again)
	}
}

func TestLinuxGuestSharesAreMountedBeforeTheJob(t *testing.T) {
	tt, logf := stubTart(t)
	was := hostVnodes
	hostVnodes = func() int { return 1048576 }
	t.Cleanup(func() { hostVnodes = was })
	ctx := context.Background()
	img := protocol.ImageSpec{Name: "ubuntu", Source: "ghcr.io/my-compute-cloud/ubuntu-runner:24.04", Platform: "linux"}
	if err := tt.Prepare(ctx, img); err != nil {
		t.Fatal(err)
	}
	// The script has several lines, so the whole log is read rather than its calls.
	mounted := func() bool {
		b, _ := os.ReadFile(logf)
		return strings.Contains(string(b), "exec mcc-shared /bin/bash -c") &&
			strings.Contains(string(b), `sudo mount -t virtiofs com.apple.virtio-fs.automount "$D"`) &&
			strings.Contains(string(b), `D="`+executor.LinuxSharesDir+`"`)
	}
	h, err := tt.Start(ctx, "bare", img, executor.StartOptions{})
	if err != nil {
		t.Fatal(err)
	}
	_ = tt.Stop(ctx, h)
	if b, _ := os.ReadFile(logf); strings.Contains(string(b), "mount -t virtiofs") || strings.Contains(string(b), "mcc-share-inodes") {
		t.Fatal("a mount, or its watcher, was set up although nothing is shared")
	}
	h, err = tt.Start(ctx, "shared", img, executor.StartOptions{
		SharedDirs: map[string]executor.SharedDir{"mcc-runner": {Path: "/runner/2.330.0"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = tt.Stop(ctx, h)
	if !mounted() {
		t.Fatalf("the shares were not mounted in the Linux guest: %q", calls(t, logf))
	}
	// And the guest is made to forget files on the shares before it holds too many of the
	// host's vnodes.
	b, _ := os.ReadFile(logf)
	for _, want := range []string{"systemd-run --unit=mcc-share-inodes", `$1 == "fuse_inode"`, "-gt 209715", "echo 2 > /proc/sys/vm/drop_caches"} {
		if !strings.Contains(string(b), want) {
			t.Errorf("missing %q in what the Linux guest was asked:\n%s", want, b)
		}
	}
}

// sessionVM is a VM the fake tart runs commands in, and what its guest will say of a command
// asked about: 0 still there, 4 gone, 3 not started, anything else no answer.
func sessionVM(t *testing.T, check string) (*Tart, executor.Handle) {
	t.Helper()
	tt, logf := stubTart(t)
	tt.ExecCheckEvery = 20 * time.Millisecond
	if check != "" {
		if err := os.WriteFile(filepath.Join(filepath.Dir(logf), "check"), []byte(check), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return tt, executor.Handle{Name: "mcc-a1"}
}

// A guest agent restarted under a command kills it but leaves tart exec waiting for ever. The
// job's VM, its slot and the host's drain all waited with it, for days.
func TestACommandGoneFromTheGuestEndsItsExec(t *testing.T) {
	tt, h := sessionVM(t, "4")
	done := make(chan struct{})
	var code int
	var err error
	go func() {
		code, err = tt.Exec(context.Background(), h, executor.Command{Script: "hang-forever"})
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("Exec still waits on a command the guest says is gone")
	}
	if !errors.Is(err, ErrSessionLost) || code != -1 {
		t.Fatalf("Exec: code %d, %v", code, err)
	}
}

func TestACommandStillInTheGuestIsLeftToFinish(t *testing.T) {
	for _, c := range []struct{ name, check string }{
		{"still there", "0"},
		{"not started yet", "3"},
		{"no answer from the guest", "7"},
	} {
		t.Run(c.name, func(t *testing.T) {
			tt, h := sessionVM(t, c.check)
			code, err := tt.Exec(context.Background(), h, executor.Command{Script: "sleep-a-while"})
			if err != nil || code != 0 {
				t.Fatalf("Exec: code %d, %v", code, err)
			}
		})
	}
}

func TestALinuxGuestDoesNotUpgradeItselfWhileItWorks(t *testing.T) {
	tt, logf := stubTart(t)
	ctx := context.Background()
	img := protocol.ImageSpec{Name: "ubuntu", Source: "ghcr.io/my-compute-cloud/ubuntu-runner:24.04", Platform: "linux"}
	if err := tt.Prepare(ctx, img); err != nil {
		t.Fatal(err)
	}
	// With nothing shared too: the guest upgrades itself whether or not it mounts anything.
	h, err := tt.Start(ctx, "bare", img, executor.StartOptions{})
	if err != nil {
		t.Fatal(err)
	}
	_ = tt.Stop(ctx, h)
	b, _ := os.ReadFile(logf)
	for _, want := range []string{"exec mcc-bare /bin/bash -c", "unattended-upgrades.service", "sudo systemctl mask $units"} {
		if !strings.Contains(string(b), want) {
			t.Fatalf("missing %q in what the Linux guest was asked:\n%s", want, b)
		}
	}
	// A macOS guest is asked nothing of the kind.
	mac := protocol.ImageSpec{Name: "tahoe", Source: "ghcr.io/x:tahoe", Platform: "darwin"}
	if err := tt.Prepare(ctx, mac); err != nil {
		t.Fatal(err)
	}
	h, err = tt.Start(ctx, "mac", mac, executor.StartOptions{})
	if err != nil {
		t.Fatal(err)
	}
	_ = tt.Stop(ctx, h)
	for _, c := range calls(t, logf) {
		if strings.HasPrefix(c, "exec mcc-mac") && !strings.HasSuffix(c, " true") {
			t.Fatalf("a macOS guest was asked %q", c)
		}
	}
}

// Each Linux VM may keep a fifth of the host's vnodes on its shares: about 200000 once the
// agent's nix-darwin module has raised them, and never fewer than 50000, as with macOS's own.
func TestALinuxGuestKeepsAFifthOfTheHostsVnodes(t *testing.T) {
	for _, c := range []struct{ vnodes, want int }{
		{1048576, 209715},
		{263168, 52633},
		{100000, 50000},
		{0, 50000},
	} {
		if got := shareInodeLimit(c.vnodes); got != c.want {
			t.Errorf("with %d vnodes a guest may keep %d, want %d", c.vnodes, got, c.want)
		}
	}
	if maxVnodes() <= 0 && runtime.GOOS == "darwin" {
		t.Error("kern.maxvnodes could not be read")
	}
}
