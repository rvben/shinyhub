package deploy

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

// pythonApp is an app whose versions have a real Python environment, with the
// store precompileModules keeps for it.
type pythonApp struct{ appsDir, store string }

func newPythonApp(t *testing.T) pythonApp {
	t.Helper()
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("needs python3")
	}
	// They would move or suppress the compiled modules of the test's own runs.
	t.Setenv("PYTHONDONTWRITEBYTECODE", "")
	t.Setenv("PYTHONPYCACHEPREFIX", "")
	app := pythonApp{appsDir: t.TempDir()}
	app.store = filepath.Join(appBuildCacheDir(app.appsDir, "demo"), buildCacheBytecode)
	mustMkdir(t, app.store)
	return app
}

// version adds a version with the given modules installed, by their path in
// site-packages.
func (a pythonApp) version(t *testing.T, name string, modules map[string]string) pythonVersion {
	t.Helper()
	v := pythonVersion{dir: BundleDir(a.appsDir, "demo", name)}
	mustMkdir(t, v.dir)
	if out, err := exec.Command("python3", "-m", "venv", "--without-pip", filepath.Join(v.dir, ".venv")).CombinedOutput(); err != nil {
		t.Skipf("python3 cannot create an environment: %v\n%s", err, out)
	}
	found, err := filepath.Glob(filepath.Join(v.dir, ".venv", "lib", "python*", "site-packages"))
	if err != nil || len(found) != 1 {
		t.Fatalf("site-packages = %v (%v)", found, err)
	}
	v.packages = found[0]
	for path, source := range modules {
		putFile(t, filepath.Join(v.packages, path), source)
	}
	return v
}

func (a pythonApp) precompile(t *testing.T, v pythonVersion) {
	t.Helper()
	if out, err := a.runBytecode(v, time.Minute); err != nil || len(out) > 0 {
		t.Fatalf("bytecode.py: %v\n%s", err, out)
	}
}

// runBytecode runs bytecode.py for v with the given limit. It gives up on a
// script that is still there long after.
func (a pythonApp) runBytecode(v pythonVersion, limit time.Duration) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), limit+20*time.Second)
	defer cancel()
	argv := bytecodeCommand(v.dir, a.store, filepath.Join(a.appsDir, "demo", "uv-python"), limit)
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.WaitDelay = time.Second
	return cmd.CombinedOutput()
}

type pythonVersion struct{ dir, packages string }

// run runs a Python statement in the version's environment, as its app would.
func (v pythonVersion) run(t *testing.T, code string) string {
	t.Helper()
	out, err := exec.Command(appPython(v.dir), "-c", code).CombinedOutput()
	if err != nil {
		t.Fatalf("%s: %v\n%s", code, err, out)
	}
	return strings.TrimSpace(string(out))
}

// compiled returns the compiled form of a module, or "" when it has none.
func (v pythonVersion) compiled(t *testing.T, module string) string {
	t.Helper()
	dir, name := filepath.Split(module)
	found, err := filepath.Glob(filepath.Join(v.packages, dir, "__pycache__", name+".*.pyc"))
	if err != nil || len(found) > 1 {
		t.Fatalf("compiled forms of %s: %v (%v)", module, found, err)
	}
	return strings.Join(found, "")
}

// loadsCompiled reports whether importing module uses the compiled form that is
// there, instead of compiling the source again.
func (v pythonVersion) loadsCompiled(t *testing.T, module string) bool {
	t.Helper()
	pyc := v.compiled(t, module)
	if pyc == "" {
		return false
	}
	cmd := exec.Command(appPython(v.dir), "-v", "-c", "import "+strings.ReplaceAll(module, "/", "."))
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("import %s: %v\n%s", module, err, out)
	}
	return bytes.Contains(out, []byte(pyc+" matches "))
}

// A new version starts with the modules compiled that the previous one used:
// from its own sources, and under its own file names.
func TestBytecode_CompilesWhatThePreviousVersionUsed(t *testing.T) {
	app := newPythonApp(t)
	v1 := app.version(t, "1", map[string]string{
		"same.py":         "def path(): return path.__code__.co_filename\n",
		"pkg/__init__.py": "",
		"pkg/changed.py":  "value = 'old'\n",
		"removed.py":      "",
		"broken.py":       "",
		"unused.py":       "",
	})
	v1.run(t, "import same, pkg.changed, removed, broken")
	if v1.compiled(t, "same") == "" || v1.compiled(t, "unused") != "" {
		t.Fatal("the previous version must have exactly the modules it imported compiled")
	}
	v2 := app.version(t, "2", map[string]string{
		"same.py":         "def path(): return path.__code__.co_filename\n",
		"pkg/__init__.py": "",
		"pkg/changed.py":  "value = 'new'\n",
		"broken.py":       "value = (\n",
		"unused.py":       "",
	})
	app.precompile(t, v2)

	for _, module := range []string{"same", "pkg/__init__", "pkg/changed"} {
		if !v2.loadsCompiled(t, module) {
			t.Errorf("%s is compiled on import", module)
		}
	}
	for _, module := range []string{"removed", "broken", "unused"} {
		if pyc := v2.compiled(t, module); pyc != "" {
			t.Errorf("%s has a compiled form: %s", module, pyc)
		}
	}
	if got := v2.run(t, "import pkg.changed; print(pkg.changed.value)"); got != "new" {
		t.Errorf("changed module = %q, want the new version's", got)
	}
	want, err := filepath.EvalSymlinks(filepath.Join(v2.packages, "same.py"))
	if err != nil {
		t.Fatal(err)
	}
	if got, err := filepath.EvalSymlinks(v2.run(t, "import same; print(same.path())")); err != nil || got != want {
		t.Errorf("file name in a traceback = %q (%v), want %q", got, err, want)
	}

	// A post-deploy hook can still change a module, even without changing its
	// size or time.
	changed := filepath.Join(v2.packages, "pkg", "changed.py")
	info := fileState(t, changed)
	putFile(t, changed, "value = 'hot'\n")
	if err := os.Chtimes(changed, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	if got := v2.run(t, "import pkg.changed; print(pkg.changed.value)"); got != "hot" {
		t.Errorf("module changed after it was compiled = %q, want the change", got)
	}

	// The next version finds them in the store.
	kept, err := os.ReadDir(app.store)
	if err != nil || len(kept) != 3 {
		t.Fatalf("store = %v (%v), want the three compiled modules", kept, err)
	}
	v3 := app.version(t, "3", map[string]string{"same.py": "def path(): return path.__code__.co_filename\n"})
	before := fileState(t, filepath.Join(app.store, kept[0].Name()))
	app.precompile(t, v3)
	if !v3.loadsCompiled(t, "same") {
		t.Error("a module from the store is compiled on import")
	}
	if after := fileState(t, filepath.Join(app.store, kept[0].Name())); !os.SameFile(before, after) {
		t.Error("a stored module was compiled again")
	}
}

func fileState(t *testing.T, path string) os.FileInfo {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return info
}

// An app can write its own version's directory. What it leaves there as the
// compiled form of a module must reach neither the store nor another version.
func TestBytecode_IgnoresCompiledModulesOfThePreviousVersion(t *testing.T) {
	app := newPythonApp(t)
	source := map[string]string{"mod.py": "value = 'honest'\n"}
	v1 := app.version(t, "1", source)
	// An unchecked compiled form: Python runs it whatever the source says.
	putFile(t, filepath.Join(v1.packages, "planted.py"), "value = 'planted'\n")
	v1.run(t, `import py_compile, importlib.util as u
py_compile.compile(r"`+filepath.Join(v1.packages, "planted.py")+`", cfile=u.cache_from_source(r"`+filepath.Join(v1.packages, "mod.py")+`"),
    invalidation_mode=py_compile.PycInvalidationMode.UNCHECKED_HASH)`)
	if got := v1.run(t, "import mod; print(mod.value)"); got != "planted" {
		t.Fatalf("the previous version runs %q, want the planted module", got)
	}

	v2 := app.version(t, "2", source)
	app.precompile(t, v2)
	if !v2.loadsCompiled(t, "mod") {
		t.Error("the module is not compiled")
	}
	if got := v2.run(t, "import mod; print(mod.value)"); got != "honest" {
		t.Errorf("the new version runs %q, want its own source", got)
	}
}

// Python fails the import of a truncated or damaged compiled module instead of
// falling back to the source.
func TestBytecode_RepairsADamagedStore(t *testing.T) {
	for name, damage := range map[string]func([]byte) []byte{
		"changed":   func(b []byte) []byte { b[len(b)/2] ^= 0xff; return b },
		"truncated": func(b []byte) []byte { return b[:len(b)-1] },
		"empty":     func([]byte) []byte { return nil },
	} {
		t.Run(name, func(t *testing.T) {
			app := newPythonApp(t)
			source := map[string]string{"mod.py": "value = 'a longer constant, so there is something to damage'\n"}
			app.version(t, "1", source).run(t, "import mod")
			app.precompile(t, app.version(t, "2", source))
			kept, err := filepath.Glob(filepath.Join(app.store, "*"))
			if err != nil || len(kept) != 1 {
				t.Fatalf("store = %v (%v)", kept, err)
			}
			whole, err := os.ReadFile(kept[0])
			if err != nil {
				t.Fatal(err)
			}
			damaged := damage(whole)
			if err := os.WriteFile(kept[0], damaged, 0o644); err != nil {
				t.Fatal(err)
			}
			v3 := app.version(t, "3", source)
			app.precompile(t, v3)
			if !v3.loadsCompiled(t, "mod") {
				t.Error("the module is not compiled")
			}
			if now, err := os.ReadFile(kept[0]); err != nil || bytes.Equal(now, damaged) {
				t.Errorf("the store still has the damaged entry (%v)", err)
			}
		})
	}
}

// A package can hold anything under a module's name. Reading a named pipe waits
// for a writer that never comes.
func TestBytecode_SkipsWhatIsNotAFile(t *testing.T) {
	app := newPythonApp(t)
	v1 := app.version(t, "1", map[string]string{"mod.py": "", "pipe.py": "", "folder.py": ""})
	v1.run(t, "import mod, pipe, folder")
	v2 := app.version(t, "2", map[string]string{"mod.py": "", "folder.py/x": ""})
	if err := syscall.Mkfifo(filepath.Join(v2.packages, "pipe.py"), 0o644); err != nil {
		t.Fatal(err)
	}
	app.precompile(t, v2)
	if !v2.loadsCompiled(t, "mod") {
		t.Error("mod is compiled on import")
	}
}

// Only the script's first process is stopped when its time is up, and its
// workers keep the output open, so they have to end by themselves.
func TestBytecode_EndsAWorkerThatHangs(t *testing.T) {
	app := newPythonApp(t)
	source := map[string]string{"mod.py": "value = 1\n"}
	app.version(t, "1", source).run(t, "import mod")
	app.precompile(t, app.version(t, "2", source))
	entries, err := os.ReadDir(app.store)
	if err != nil || len(entries) != 1 {
		t.Fatalf("store = %v (%v), want the one module", entries, err)
	}
	kept := filepath.Join(app.store, entries[0].Name())
	if err := errors.Join(os.Remove(kept), syscall.Mkfifo(kept, 0o644)); err != nil {
		t.Fatal(err)
	}
	out, err := app.runBytecode(app.version(t, "3", source), time.Second)
	if err != nil || !strings.Contains(string(out), "stopped by signal") {
		t.Errorf("err = %v, output %q; want the hanging worker ended and reported", err, out)
	}
}

// A version that never started has nothing compiled, so the one before it
// tells which modules the app uses.
func TestBytecode_SkipsVersionsThatNeverRan(t *testing.T) {
	app := newPythonApp(t)
	source := map[string]string{"mod.py": "value = 1\n"}
	app.version(t, "1", source).run(t, "import mod")
	app.version(t, "2", source)
	v3 := app.version(t, "3", source)
	app.precompile(t, v3)
	if !v3.loadsCompiled(t, "mod") {
		t.Error("the module is not compiled")
	}
}

// compileUserPython takes an interpreter on once, unless there is output. A
// library that cannot be written stays that way, while a full disk, for one,
// does not, and the next deploy must try again.
func TestBytecode_ReportsALibraryItShouldTryAgain(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("no python3")
	}
	for name, tc := range map[string]struct {
		prepare  func(library string) error
		reported bool
	}{
		"writable":  {func(string) error { return nil }, false},
		"read-only": {func(library string) error { return os.Chmod(library, 0o555) }, false},
		"another error": {func(library string) error {
			return os.WriteFile(filepath.Join(library, "__pycache__"), nil, 0o644)
		}, true},
	} {
		t.Run(name, func(t *testing.T) {
			managed := t.TempDir()
			library := filepath.Join(managed, "cpython", "lib", "python3")
			putFile(t, filepath.Join(library, "os.py"), "x = 1\n")
			t.Cleanup(func() { _ = os.Chmod(library, 0o755) })
			if err := tc.prepare(library); err != nil {
				t.Fatal(err)
			}
			argv := bytecodeArgv(python, time.Minute, "", managed, "")
			script := slices.Index(argv, bytecodeScript)
			argv[script] = fmt.Sprintf("import os\nos.__file__ = %q\n", filepath.Join(library, "os.py")) + bytecodeScript
			out, err := exec.Command(argv[0], argv[1:]...).CombinedOutput()
			if err != nil {
				t.Fatalf("%v\n%s", err, out)
			}
			if reported := len(out) > 0; reported != tc.reported {
				t.Errorf("output %q, want some = %v", out, tc.reported)
			}
			if name == "writable" {
				if compiled, _ := filepath.Glob(filepath.Join(library, "__pycache__", "os.*.pyc")); len(compiled) != 1 {
					t.Errorf("compiled %v, want the one module of the library", compiled)
				}
			}
		})
	}
}

func TestPreviousPythonEnvs(t *testing.T) {
	appsDir := t.TempDir()
	for _, version := range []string{"1001", "1002", "1003", "1004"} {
		mustMkdir(t, filepath.Join(BundleDir(appsDir, "demo", version), ".venv"))
	}
	mustMkdir(t, BundleDir(appsDir, "demo", "1005"))
	var got []string
	for _, env := range previousPythonEnvs(BundleDir(appsDir, "demo", "1003")) {
		got = append(got, filepath.Base(filepath.Dir(env)))
	}
	if want := []string{"1004", "1002", "1001"}; !slices.Equal(got, want) {
		t.Errorf("versions = %v, want %v", got, want)
	}
}

// installUserPython puts an interpreter where uv installs one for the service
// user, reached as uv does it: through a link for the minor version. It returns
// the interpreter and its installation directory.
func installUserPython(t *testing.T, home, script string) (python, root string) {
	t.Helper()
	t.Setenv("HOME", home)
	t.Setenv("XDG_DATA_HOME", "")
	store := filepath.Join(home, ".local", "share", "uv", "python")
	root = filepath.Join(store, "cpython-3.99.1-test")
	python = filepath.Join(root, "bin", "python3.99")
	putFile(t, python, script)
	if err := os.Chmod(python, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Base(root), filepath.Join(store, "cpython-3.99-test")); err != nil {
		t.Fatal(err)
	}
	return python, root
}

// usePython makes python the interpreter of the version in bundleDir.
func usePython(t *testing.T, bundleDir, python string) {
	t.Helper()
	mustMkdir(t, filepath.Dir(appPython(bundleDir)))
	_ = os.Remove(appPython(bundleDir))
	if err := os.Symlink(python, appPython(bundleDir)); err != nil {
		t.Fatal(err)
	}
}

// The app can write the link to its interpreter, and what userPython returns is
// run with write access to that directory: it must be an installation of uv's.
func TestUserPython(t *testing.T) {
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	python, root := installUserPython(t, home, "")
	store := filepath.Dir(root)
	bundleDir := filepath.Join(home, "apps", "demo", "versions", "1")

	for name, tc := range map[string]struct{ link, python, root string }{
		"installed by uv":          {python, python, root},
		"through the minor link":   {filepath.Join(store, "cpython-3.99-test", "bin", "python3.99"), python, root},
		"of the system":            {filepath.Join(home, "usr", "bin", "python3"), "", ""},
		"next to the store":        {store + "-other/cpython-3.99.1-test/bin/python3", "", ""},
		"in the store itself":      {filepath.Join(store, "python3"), "", ""},
		"out of the store by dots": {store + "/../../bin/python3", "", ""},
		"missing":                  {"", "", ""},
	} {
		t.Run(name, func(t *testing.T) {
			if tc.link == "" {
				_ = os.Remove(appPython(bundleDir))
			} else {
				if _, err := os.Stat(tc.link); err != nil {
					putFile(t, tc.link, "")
				}
				usePython(t, bundleDir, tc.link)
			}
			python, root := userPython(bundleDir)
			if root != tc.root || root != "" && python != tc.python {
				t.Errorf("userPython = %q in %q, want %q in %q", python, root, tc.python, tc.root)
			}
		})
	}

	t.Run("XDG_DATA_HOME", func(t *testing.T) {
		usePython(t, bundleDir, python)
		t.Setenv("XDG_DATA_HOME", filepath.Join(home, "elsewhere"))
		if _, root := userPython(bundleDir); root != "" {
			t.Errorf("root = %q, want none outside XDG_DATA_HOME", root)
		}
		t.Setenv("XDG_DATA_HOME", filepath.Join(home, ".local", "share"))
		if _, got := userPython(bundleDir); got != root {
			t.Errorf("root = %q, want %q", got, root)
		}
	})
}
