package main

import (
	"embed"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// added are files that become a part of package runtime.
//
//go:embed runtime/*.go
var added embed.FS

// changed are the places in package runtime that call them. If a new version of
// Go no longer has one of these texts, or has it twice, the build stops.
var changed = []struct{ file, old, new string }{
	{"os_tamago.go", "const preemptMSupported = false\n\nfunc preemptM(mp *m) {}\n", "const preemptMSupported = true\n"},

	// the scheduler
	{"proc.go", "\n\t// tamago only:\n\t// wake the signal receiver", `
	if gp, again := raspi5Next(); again {
		goto top
	} else if gp != nil {
		return gp, false, false
	}

	// tamago only:
	// wake the signal receiver`},
	{"proc.go", "\tif !haveSysmon && next {\n", "\tif raspi5Put(pp, gp) {\n\t\treturn\n\t}\n\tif !haveSysmon && next {\n"},
	{"proc.go", "\t\trunqput(pp, gp, true)\n\t} else {\n", "\t\trunqput(pp, gp, true)\n\t} else if !raspi5Put(pp, gp) {\n"},

	// stopping the world
	{"proc.go", "\t\tif pp.status != _Prunning {\n\t\t\tcontinue\n\t\t}\n\t\tif preemptone(pp) {\n",
		"\t\tif pp.status != _Prunning || raspi5Later(pp) {\n\t\t\tcontinue\n\t\t}\n\t\tif preemptone(pp) {\n"},
	{"proc.go", "\twait := sched.stopwait > 0\n", "\traspi5Stopped()\n\tgoos_overlay.Wake(0)\n\twait := sched.stopwait > 0\n"},
	{"proc.go", "\tpp.gcStopTime = nanotime()\n\tsched.stopwait--\n\tif", "\tpp.gcStopTime = nanotime()\n\tsched.stopwait--\n\traspi5Stopped()\n\tif"},
	{"proc.go", "\t\tpp.status = _Pidle\n\t\tif runqempty(pp) {\n", "\t\tpp.status = _Pidle\n\t\tif runqempty(pp) && !raspi5Keep(pp) {\n"},

	{"proc.go", "\t\t\tp.m = 0\n\t\t\tif mp.nextp != 0 {\n\t\t\t\tthrow(\"startTheWorld: inconsistent mp->nextp\")\n\t\t\t}\n\t\t\tmp.nextp.set(p)\n",
		"\t\t\tif mp.nextp != 0 {\n\t\t\t\tthrow(\"startTheWorld: inconsistent mp->nextp\")\n\t\t\t}\n\t\t\traspi5Give(mp, p)\n"},

	// the garbage collector's share of the cores
	{"mgc.go", "startCycle(now, int(gomaxprocs), trigger)", "startCycle(now, raspi5Shared(now), trigger)"},
	{"mgc.go", "endCycle(now, int(gomaxprocs))", "endCycle(now, int(gcCPULimiter.nprocs))"},

	// growing the heap
	{"mem_sbrk.go", "p = uintptr(sbrk(n))", "p = uintptr(raspi5Sbrk(n))"},
	{"mem_sbrk.go", "r := sbrk(p + size - bloc)", "r := raspi5Sbrk(p + size - bloc)"},
	{"malloc.go", "\t\t// Register the arena in allArenas if requested.\n", "\t\tr.zeroedBase = heapArenaBytes\n"},
}

// changeRuntime writes into dir what makes go build use our version of package
// runtime. The toolchain itself stays as it is.
func changeRuntime(goCmd, dir string) (overlay string, err error) {
	c := exec.Command(goCmd, "env", "GOROOT")
	c.Stderr = os.Stderr
	out, err := c.Output()
	if err != nil {
		return "", fmt.Errorf("finding TamaGo: %w", err)
	}
	// TamaGo installs itself on first use and writes about it before the answer.
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	root := filepath.Join(lines[len(lines)-1], "src", "runtime")

	files := map[string]string{}
	entries, err := added.ReadDir("runtime")
	if err != nil {
		return "", err
	}
	for _, e := range entries {
		b, err := added.ReadFile("runtime/" + e.Name())
		if err != nil {
			return "", err
		}
		files["raspi5_"+e.Name()] = string(b)
	}
	for _, c := range changed {
		if files[c.file] == "" {
			b, err := os.ReadFile(filepath.Join(root, c.file))
			if err != nil {
				return "", err
			}
			files[c.file] = string(b)
		}
		if n := strings.Count(files[c.file], c.old); n != 1 {
			return "", fmt.Errorf("this version of TamaGo does not fit: %s has %d times %q", c.file, n, c.old)
		}
		files[c.file] = strings.Replace(files[c.file], c.old, c.new, 1)
	}

	replace := map[string]string{}
	for name, text := range files {
		file := filepath.Join(dir, name)
		if err := os.WriteFile(file, []byte(text), 0o644); err != nil {
			return "", err
		}
		replace[filepath.Join(root, name)] = file
	}
	b, err := json.Marshal(map[string]any{"Replace": replace})
	if err != nil {
		return "", err
	}
	overlay = filepath.Join(dir, "overlay.json")
	return overlay, os.WriteFile(overlay, b, 0o644)
}
