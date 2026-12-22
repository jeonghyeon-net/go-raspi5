package main

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// The tests start their own program again as the raspi5 command.
func TestMain(m *testing.M) {
	if os.Getenv("RASPI5_COMMAND") != "" {
		main()
		return
	}
	os.Exit(m.Run())
}

// tools are scripts in place of the programs that raspi5 starts.
type tools struct {
	t   *testing.T
	dir string
}

func newTools(t *testing.T) tools {
	if runtime.GOOS == "windows" {
		t.Skip("needs a shell")
	}
	return tools{t, t.TempDir()}
}

func (s tools) path(name string) string { return filepath.Join(s.dir, name) }

func (s tools) write(name, text string) {
	s.t.Helper()
	text = strings.ReplaceAll(text, "DIR", s.dir)
	if err := os.WriteFile(s.path(name), []byte(text), 0o700); err != nil {
		s.t.Fatal(err)
	}
}

func (s tools) read(name string) string {
	s.t.Helper()
	b, err := os.ReadFile(s.path(name))
	if err != nil {
		s.t.Fatal(err)
	}
	return string(b)
}

// raspi5 runs the command with a go command that "builds" a small program.
func (s tools) raspi5(args ...string) (stdout, stderr string, err error) {
	s.t.Helper()
	texts := map[string]string{}
	for _, c := range changed {
		texts[c.file] += c.old + "\n"
	}
	if err := os.MkdirAll(s.path("src/runtime"), 0o700); err != nil {
		s.t.Fatal(err)
	}
	for name, text := range texts {
		s.write("src/runtime/"+name, text)
	}
	s.write("go", `#!/bin/sh
if [ "$1" != build ]; then echo DIR; exit; fi
printf '%s\n' "$GOOS" "$@" > DIR/built
while [ "$1" != -o ]; do shift; done
[ "$3" != ./broken ] && cp `+writeELF(s.t, 0x210000, 0x210000, "program", 0)+` "$2"
`)
	c := exec.Command(os.Args[0], args...)
	c.Env = append(os.Environ(), "RASPI5_COMMAND=1", "TAMAGO="+s.path("go"), "QEMU="+s.path("qemu"))
	var out, errs bytes.Buffer
	c.Stdout, c.Stderr = &out, &errs
	err = c.Run()
	return out.String(), errs.String(), err
}

func TestRun(t *testing.T) {
	s := newTools(t)
	s.write("qemu", "#!/bin/sh\nprintf '%s\\n' \"$@\"\n")
	out, errs, err := s.raspi5("run", "-o", s.path("out"), "-tags", "mine", "-ldflags", "-X main.version=1", "./app", "-nic", "user")
	if err != nil {
		t.Fatal(err, errs)
	}
	if !strings.HasSuffix(out, "-kernel\n"+s.path("out/kernel_2712.img")+"\n-nic\nuser\n") {
		t.Errorf("the emulator got %q", out)
	}
	built := s.read("built")
	for _, want := range []string{"tamago\nbuild\n", "\nlinkcpuinit,mine\n", " -X main.version=1\n", "\n./app\n"} {
		if !strings.Contains(built, want) {
			t.Errorf("no %q in %q", want, built)
		}
	}
	if !strings.Contains(s.read("out/kernel_2712.img"), "program") || s.read("out/config.txt") != string(configTxt) {
		t.Error("the files for the card are wrong")
	}
	if _, err := os.Stat(s.path("out/app.elf")); err == nil {
		t.Error("the ELF file was left behind")
	}
}

func TestMistakes(t *testing.T) {
	s := newTools(t)
	for _, tt := range []struct {
		args string
		want string
	}{
		{"", "usage:"},
		{"fly", "usage:"},
		{"try", "usage:"},
		{"build -o DIR/out ./broken", "raspi5: building ./broken: exit status 1"},
		{"run -o DIR/out", "https://github.com/jeonghyeon-net/qemu-raspi5"}, // there is no emulator
		{"firmware -o DIR/out toaster", `no firmware for "toaster"`},
	} {
		_, errs, err := s.raspi5(strings.Fields(strings.ReplaceAll(tt.args, "DIR", s.dir))...)
		if err == nil || !strings.Contains(errs, tt.want) {
			t.Errorf("raspi5 %s: %v, %q", tt.args, err, errs)
		}
	}
}

// The scripts for the Pi run here, with other paths.
func TestTry(t *testing.T) {
	s := newTools(t)
	s.write("ssh", `#!/bin/sh
echo "$@" | head -n 1 >> DIR/calls
for script; do :; done
reboot() {
	[ "$1" = '0 tryboot' ] && cp DIR/raspi5-try.img DIR/booted.img && cp DIR/tryboot.txt DIR/booted.txt && echo second > DIR/id
}
eval "$(printf '%s' "$script" |
	sed 's,/proc/sys/kernel/random/boot_id,DIR/id,; s,/boot/firmware,DIR,g; s,/dev/mem,DIR/mem,; s,/tmp,DIR,g')"
`)
	mem, err := os.Create(s.path("mem"))
	if err != nil {
		t.Fatal(err)
	}
	defer mem.Close()
	start := func(logs ...string) (string, string, error) {
		s.write("id", "first\n")
		for i, log := range logs {
			if _, err := mem.WriteAt(append([]byte(log), make([]byte, 100)...), int64(944+16*i)<<20); err != nil {
				t.Fatal(err)
			}
		}
		return s.raspi5("try", "-o", s.path("out"), "-ssh", s.path("ssh")+" -p 22", "root@pi", "./app")
	}

	out, errs, err := start("RASPI5-LOG\nhello, wor", "RASPI5-LOG\nhello, world\nbye\nRASPI5-END\n")
	if err != nil || out != "hello, world\nbye\n" {
		t.Errorf("%q, %v, %s", out, err, errs)
	}
	if !strings.Contains(s.read("built"), ",ramlog\n") {
		t.Error("the program keeps no log")
	}
	if s.read("booted.img") != s.read("out/kernel_2712.img") || !strings.Contains(s.read("booted.txt"), "kernel=raspi5-try.img") {
		t.Error("the Pi started something else")
	}
	for _, name := range []string{"raspi5-try.img", "tryboot.txt", "raspi5.log"} {
		if _, err := os.Stat(s.path(name)); err == nil {
			t.Errorf("%s was left on the Pi", name)
		}
	}
	if calls := s.read("calls"); !strings.HasPrefix(calls, "-p 22 -o ConnectTimeout=5 root@pi ") {
		t.Errorf("ssh got %q", calls)
	}

	if out, errs, err := start("", ""); err == nil || out != "" || !strings.Contains(errs, "no complete log") {
		t.Errorf("without a log: %q, %v, %s", out, err, errs)
	}
	s.write("ssh", "#!/bin/sh\nexit 255\n")
	if _, errs, err := start(); err == nil || !strings.Contains(errs, "connecting to root@pi") {
		t.Errorf("without a Pi: %v, %s", err, errs)
	}
}

func TestFirmware(t *testing.T) {
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requests++; r.URL.Path == "/missing" {
			http.NotFound(w, r)
			return
		}
		w.Write([]byte("contents"))
	}))
	defer server.Close()
	type list = []struct{ url, sha256 string }
	good := sum([]byte("contents"))
	files["good"] = list{{server.URL + "/some/chip.bin", good}}
	files["damaged"] = list{{server.URL + "/other.bin", sum(nil)}}
	files["missing"] = list{{server.URL + "/missing", good}}
	defer func() { delete(files, "good"); delete(files, "damaged"); delete(files, "missing") }()

	dir := filepath.Join(t.TempDir(), "new")
	name := filepath.Join(dir, "chip.bin")
	for i, tt := range []struct {
		before   string // contents of the file, if any
		requests int
	}{{"", 1}, {"contents", 1}, {"half", 2}} {
		if tt.before != "" {
			if err := os.WriteFile(name, []byte(tt.before), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if err := firmware("good", dir); err != nil {
			t.Fatal(err)
		}
		if b, err := os.ReadFile(name); string(b) != "contents" || err != nil || requests != tt.requests {
			t.Errorf("%d: %q, %v, %d requests", i, b, err, requests)
		}
	}
	for _, part := range []string{"damaged", "missing", "unknown"} {
		if err := firmware(part, dir); err == nil {
			t.Errorf("%s: no error", part)
		}
	}
	if left, _ := os.ReadDir(dir); len(left) != 1 {
		t.Errorf("files left: %v", left)
	}
}
