package cli

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/sylvinus/agent-vm/internal/paths"
	"github.com/sylvinus/agent-vm/internal/state"
	"github.com/sylvinus/agent-vm/internal/vm"
	"github.com/sylvinus/agent-vm/internal/vmname"
)

// The volumes of the project's VM: which it has, which wait for its next
// start, which it keeps without an entry, and the lines skipped.
func TestDoctorVolumes(t *testing.T) {
	se := newStartEnv(t)
	se.base()
	vol := paths.Host(filepath.Join(t.TempDir(), "vol"))
	os.MkdirAll(vol, 0o755)
	file := paths.Host(filepath.Join(t.TempDir(), "f.txt"))
	os.WriteFile(file, []byte("x"), 0o644)
	out := func() string { se.run("doctor"); return se.stdout.String() }
	has := func(o string, want ...string) {
		t.Helper()
		for _, w := range want {
			if !strings.Contains(o, w) {
				t.Errorf("missing %q in:\n%s", w, o)
			}
		}
	}
	os.WriteFile(se.state.Path("volumes"), []byte(vol+":~/vol:rw\n"), 0o644)
	has(out(), "  -     volume: "+vol+" at ~/vol (rw), from the VM's first start")
	se.run("run", "true")
	has(out(), "  ok    volume: "+vol+" at /home/me.guest/vol (rw)")

	// Edited while it runs: what it lacks, what it keeps, and a line skipped.
	os.WriteFile(se.state.Path("volumes"), []byte(file+":~/.f\n"+vol+":~/other\n/missing:/x\n"), 0o644)
	has(out(),
		"  warn  volume: "+file+" at /home/me.guest/.f (ro): not in the VM yet",
		"  warn  volume: "+vol+" at /home/me.guest/other (ro): not in the VM yet",
		"  warn  volume: "+vol+" at /home/me.guest/vol: in the VM, no longer in ~/.agent-vm/volumes",
		"  warn  volumes: Mount path '/missing' (from ~/.agent-vm/volumes) does not exist, skipping.",
		"        It is mounted when the VM next starts: 'agent-vm stop', then run again.")
	if strings.Contains(se.fake.CallLog(), "edit") {
		t.Errorf("doctor changed the VM:\n%s", se.fake.CallLog())
	}
	if _, err := os.Stat(filepath.Join(string(se.state), "file-mounts")); err == nil {
		t.Error("doctor staged a file")
	}

	// Restarted: all in, nothing left over.
	se.fake.VMs[vmname.Name(se.proj)].Status = vm.Stopped
	se.run("run", "true")
	o := out()
	has(o, "  ok    volume: "+file+" at /home/me.guest/.f (ro)", "  ok    volume: "+vol+" at /home/me.guest/other (ro)")
	if strings.Contains(o, "no longer in") || strings.Contains(o, "file-mounts") {
		t.Errorf("after the restart:\n%s", o)
	}

	// The mode changed: the same folder and place are not enough.
	os.WriteFile(se.state.Path("volumes"), []byte(file+":~/.f\n"+vol+":~/other:rw\n"), 0o644)
	has(out(), "  warn  volume: "+vol+" at /home/me.guest/other (rw): ro in the VM")
	// Started with --readonly: every share is ro, as asked.
	se.fake.VMs[vmname.Name(se.proj)].Status = vm.Stopped
	se.run("--readonly", "run", "true")
	if o = out(); !strings.Contains(o, "  ok    volume: "+vol+" at /home/me.guest/other (ro)") {
		t.Errorf("--readonly:\n%s", o)
	}

	// What start refuses: said once, not waiting for a restart. A file rw
	// is refused whatever the VM's mode (here --readonly).
	os.WriteFile(se.state.Path("volumes"), []byte(file+":~/.f\n"+vol+":~/other:rw\n"+vol+":sub/../x\n"+file+":~/.g:rw\n"), 0o644)
	o = out()
	has(o, "  warn  volumes: Mount destination 'sub/../x' (from ~/.agent-vm/volumes) goes out of the project with '..', skipping.",
		"  warn  volumes: Mount entry '"+file+":~/.g:rw' (from ~/.agent-vm/volumes) requests rw on a file")
	if strings.Contains(o, "x (ro): not in the VM yet") || strings.Contains(o, ".g (ro)") || strings.Contains(o, ".g (rw)") {
		t.Errorf("refused entry said as waiting:\n%s", o)
	}

	// The file removed: an empty list, what the VM keeps said.
	os.Remove(se.state.Path("volumes"))
	has(out(), "  warn  volume: "+vol+" at /home/me.guest/other: in the VM, no longer in ~/.agent-vm/volumes",
		"  warn  volume: "+file+" at /home/me.guest/.f: in the VM, no longer in ~/.agent-vm/volumes")
}

func TestDoctor(t *testing.T) {
	se := newStartEnv(t)
	if code := se.run("doctor"); code != 1 || !strings.Contains(se.stdout.String(), "  FAIL  no base template yet") ||
		!strings.Contains(se.stdout.String(), "  ok    safe.bareRepository = explicit") || !strings.HasSuffix(se.stdout.String(), "warning(s).\n") {
		t.Errorf("no base:\n%s", se.out())
	}
	if se.run("doctor", "x") != 2 || !strings.Contains(se.out(), "Usage: agent-vm doctor") {
		t.Errorf("an argument: %s", se.out())
	}

	se.base()
	exec.Command("git", "-C", se.proj, "init", "-q").Run()
	exec.Command("git", "-C", se.proj, "config", "core.hooksPath", ".husky/_").Run()
	se.run("run", "true")
	out := func() string { se.run("doctor"); return se.stdout.String() }
	o := out()
	for _, want := range []string{
		"  ok    base is ready, built ",
		"  ok    " + vmname.Name(se.proj) + " exists",
		"  ok    running; the project share is enforced on the host (--readonly works)",
		"  ok    its shares keep every .git read-only",
		"  ok    git runs hooks from .husky/_ (core.hooksPath): every '.husky' in the project is read-only for the VM",
		"  ok    every .git is read-only for the VMs (sshfs.readonlyNames)",
		"1 running, ",
		" warning(s).\n",
	} {
		if !strings.Contains(o, want) {
			t.Errorf("missing %q in:\n%s", want, o)
		}
	}
	// The VM's shares without a name the project needs now.
	v := se.fake.VMs[vmname.Name(se.proj)]
	v.Mounts[0].SSHFS.ReadonlyNames = []string{".git", ".hg", ".sl", ".jj"}
	o = out()
	if !strings.Contains(o, "  warn  its shares keep .git read-only, but not all of .git, .hg, .sl, .jj, .husky") ||
		!strings.Contains(o, "  warn  git runs hooks from .husky/_ (core.hooksPath), which the VM can still write") {
		t.Errorf("older names:\n%s", o)
	}
	// An env others can read; a leftover scratch VM; a config risk.
	os.WriteFile(se.state.Path("env"), []byte("A=1\nB=2\nA=3\n"), 0o644)
	os.Chmod(se.state.Path("env"), 0o644)
	os.WriteFile(se.state.Marker(state.ScratchOf, "x-scratch-0000aaaa"), []byte("999999999\n"), 0o644)
	exec.Command("git", "-C", se.proj, "config", "core.fsmonitor", "./mon.sh").Run()
	o = out()
	// Permission bits mean little on Windows (see doctor.go): only the
	// count is said there.
	envReadable, envPrivate := "  warn  env is readable by other users on this machine (mode 644)", "  ok    env: 2 key(s), private to you (mode 600)"
	if runtime.GOOS == "windows" {
		envReadable, envPrivate = "  -     env: 2 key(s)", "  -     env: 2 key(s)"
	}
	for _, want := range []string{
		envReadable,
		"  warn  scratch VM x-scratch-0000aaaa was left by a run that did not finish",
		"        core.fsmonitor = ./mon.sh",
	} {
		if !strings.Contains(o, want) {
			t.Errorf("missing %q in:\n%s", want, o)
		}
	}
	os.Chmod(se.state.Path("env"), 0o600)
	if o = out(); !strings.Contains(o, envPrivate) {
		t.Errorf("env:\n%s", o)
	}
	// A mount type the host does not enforce; doctor changes nothing.
	v.MountType = "9p"
	se.fake.Calls = nil
	if o = out(); !strings.Contains(o, "  warn  running with a share the host does not confine: ") || !strings.Contains(o, `the mount type is "9p"`) {
		t.Errorf("9p:\n%s", o)
	}
	// Broken, orphaned or not: never "stopped".
	v.Status = vm.Broken
	if o = out(); !strings.Contains(o, "  warn  Broken: Lima cannot say whether it runs") {
		t.Errorf("Broken:\n%s", o)
	}
	v.Orphaned = true
	if o = out(); !strings.Contains(o, "  warn  running without Lima's host agent, cut off") {
		t.Errorf("orphaned:\n%s", o)
	}
	v.Status, v.Orphaned = vm.Running, false
	if strings.Contains(se.fake.CallLog(), "edit") || strings.Contains(se.fake.CallLog(), "start") || strings.Contains(se.fake.CallLog(), "stop") {
		t.Errorf("doctor changed the VM:\n%s", se.fake.CallLog())
	}
	// Lima's overrides, and a config Lima refuses. Host-spelled: doctor
	// spells its folders so.
	cfg := paths.Host(filepath.Join(LimaHome(se.state), "_config"))
	os.MkdirAll(cfg, 0o755)
	os.WriteFile(cfg+"/override.yaml", []byte("mounts: []\n"), 0o644)
	v.ConfigErr = errors.New("field `mounts[1].sshfs.sftpDriver` must be `builtin`")
	o = out()
	for _, want := range []string{
		"  FAIL  " + cfg + "/override.yaml adds to every VM's config",
		"  FAIL  Lima cannot read the config of " + vmname.Name(se.proj),
		"        field `mounts[1].sshfs.sftpDriver` must be `builtin`",
	} {
		if !strings.Contains(o, want) {
			t.Errorf("missing %q in:\n%s", want, o)
		}
	}
	v.ConfigErr = nil
	os.Remove(cfg + "/override.yaml")
	se.fake.Err = errors.New("broken")
	if o = out(); !strings.Contains(o, "  warn  could not query Lima") {
		t.Errorf("broken backend:\n%s", o)
	}
}
