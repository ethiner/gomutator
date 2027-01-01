package runner

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ethiner/gomutator/internal/instrument"
)

// The tests in this file check that the package hashes do not depend on the directory that a module
// is checked out to, so that the results of one checkout can be reused in another one, and that
// GOFLAGS that replace files turn the cache off.

// checkout returns an environment with the files of module in a directory of its own. go list and the
// load are real. If module has a go.work, go env reports its path in GOWORK.
func checkout(t *testing.T, module map[string]string, pkg string) *fakeEnv {
	t.Helper()
	c := newFakeEnv(t, module, map[string][]*fakeTest{pkg: {{name: "TestFit", covers: []string{"Fit"}}}})
	c.f.list = realToolchain{}.listDeps
	c.f.loader = instrument.Load
	env := map[string]string{"GOVERSION": "go1.fake", "GOWORK": ""}
	if _, ok := module["go.work"]; ok {
		env["GOWORK"] = filepath.Join(c.dir, "go.work")
	}
	c.f.env = func(context.Context, string, ...string) (map[string]string, error) { return env, nil }
	return c
}

// savedHashes returns the environment key and the package hash of every entry in the cache of c.
func (c *fakeEnv) savedHashes() (env string, fps map[string]string) {
	c.t.Helper()
	env, pkgs := readStore(c.t, c.cacheDir)
	fps = map[string]string{}
	for pkg, p := range pkgs {
		for k, e := range p.Mutants {
			if e.Fingerprint == "" {
				c.t.Errorf("%s %s has no package hash", pkg, k)
			}
			fps[pkg+" "+k] = e.Fingerprint
		}
	}
	return env, fps
}

// TestRunCacheOtherCheckout checks two checkouts, a and b, of the same module in different
// directories:
//   - With a cache each, they get the same environment key and the same package hashes.
//   - With the cache of a, b reuses everything in stage 1, with the same results.
//   - With the cache of a as the seed, b does the same, and does not write to it.
//   - After a change to a local dependency of b, b measures again, although the cache holds the
//     results of a. Then a, whose files have not changed, still reuses its own results in stage 1, and not
//     those of b (unless the dependency is one directory that both use).
func TestRunCacheOtherCheckout(t *testing.T) {
	crlf := func(s string) string { return strings.ReplaceAll(s, "\n", "\r\n") }
	// with returns a copy of module with the files in changes added or replaced.
	with := func(module, changes map[string]string) map[string]string {
		m := maps.Clone(module)
		maps.Copy(m, changes)
		return m
	}
	const relative = "=> ./lib"
	single := with(chainModule, map[string]string{"go.sum": "example.com/unused v1.0.0/go.mod h1:6zIE16KqH3CtlJyqhWAYSDWFutmJWl1SJX3ZyKSIbM0=\n"})

	for _, tt := range []struct {
		name string
		pkg  string
		// setUp returns the two checkouts.
		setUp func(t *testing.T, pkg string) (a, b *fakeEnv)
		// file, relative to b, is a file of a local dependency. Replacing old with new in it makes
		// TestFit reach Other.
		file, old, new string
	}{
		{
			name: "single module", pkg: "example.com/dd",
			setUp: func(t *testing.T, pkg string) (a, b *fakeEnv) {
				return checkout(t, single, pkg), checkout(t, single, pkg)
			},
			file: "d/d.go", old: "return 10", new: "return 100",
		},
		{
			name: "single module, CRLF in one checkout", pkg: "example.com/dd",
			setUp: func(t *testing.T, pkg string) (a, b *fakeEnv) {
				return checkout(t, single, pkg), checkout(t, with(single, map[string]string{
					"go.mod": crlf(single["go.mod"]),
					"go.sum": crlf(single["go.sum"]),
				}), pkg)
			},
			file: "d/d.go", old: "return 10", new: "return 100",
		},
		{
			name: "workspace", pkg: "example.com/ws",
			setUp: func(t *testing.T, pkg string) (a, b *fakeEnv) {
				return checkout(t, workspaceModule, pkg), checkout(t, with(workspaceModule, map[string]string{
					"go.work": crlf(workspaceModule["go.work"]),
				}), pkg)
			},
			file: "b/b.go", old: "min(n, 20)", new: "min(n, 200)",
		},
		{
			name: "relative replace", pkg: "example.com/rp",
			setUp: func(t *testing.T, pkg string) (a, b *fakeEnv) {
				return checkout(t, replaceModule, pkg), checkout(t, replaceModule, pkg)
			},
			file: "lib/inner/inner.go", old: "return 20", new: "return 200",
		},
		{
			// go.mod is part of the environment key as it is, so the checkouts have the same key only
			// if the absolute path in it is the same, that is, if they use the same directory.
			name: "absolute replace, one directory for both", pkg: "example.com/rp",
			setUp: func(t *testing.T, pkg string) (a, b *fakeEnv) {
				shared := t.TempDir()
				module, lib := map[string]string{}, map[string]string{}
				for name, src := range replaceModule {
					if rest, ok := strings.CutPrefix(name, "lib/"); ok {
						lib[rest] = src
					} else {
						module[name] = src
					}
				}
				writeModule(t, shared, lib)
				module["go.mod"] = strings.Replace(module["go.mod"], relative, fmt.Sprintf("=> %q", filepath.ToSlash(shared)), 1)
				return checkout(t, module, pkg), checkout(t, module, pkg)
			},
			file: "", old: "return 20", new: "return 200", // the path of the file is only known after setUp
		},
		{
			// In a workspace, go.mod is not part of the environment key, so the absolute path may point
			// into each checkout. go list reports it, but it must not get into the package hash.
			name: "absolute replace into each checkout of a workspace", pkg: "example.com/rp",
			setUp: func(t *testing.T, pkg string) (a, b *fakeEnv) {
				module := with(replaceModule, map[string]string{"go.work": "go 1.22\n\nuse .\n"})
				a, b = checkout(t, module, pkg), checkout(t, module, pkg)
				for _, c := range []*fakeEnv{a, b} {
					c.edit("go.mod", relative, fmt.Sprintf("=> %q", filepath.ToSlash(filepath.Join(c.dir, "lib"))))
				}
				return a, b
			},
			file: "lib/inner/inner.go", old: "return 20", new: "return 200",
		},
		{
			name: "vendor", pkg: "example.com/rp",
			setUp: func(t *testing.T, pkg string) (a, b *fakeEnv) {
				a, b = checkout(t, replaceModule, pkg), checkout(t, replaceModule, pkg)
				for _, c := range []*fakeEnv{a, b} {
					cmd := exec.Command("go", "mod", "vendor")
					cmd.Dir = c.dir
					if out, err := cmd.CombinedOutput(); err != nil {
						t.Fatalf("go mod vendor: %v\n%s", err, out)
					}
				}
				return a, b
			},
			file: "vendor/example.com/lib/inner/inner.go", old: "return 20", new: "return 200",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			parallelRun(t)
			a, b := tt.setUp(t, tt.pkg)
			shared := tt.file == ""
			if shared {
				tt.file = sharedLibFile(t, a, b)
			}

			_, want := a.run()
			if len(want) != 10 {
				t.Fatalf("got %d mutants, want 10 (1 site each in Fit and Other, × 5)", len(want))
			}
			b.run()
			envA, fpsA := a.savedHashes()
			envB, fpsB := b.savedHashes()
			if envA != envB {
				t.Errorf("the environment keys differ: %s and %s", envA, envB)
			}
			if len(fpsA) != 10 || !maps.Equal(fpsA, fpsB) {
				t.Errorf("the package hashes differ (or are not 10):\n%v\n%v", fpsA, fpsB)
			}

			reusesAll := func(step string, cfg Config) {
				t.Helper()
				rep, got := b.runConfig(cfg)
				expectRuns(t, step, rep, 0, 0, 0)
				if rep.TestRuns != 0 || rep.RecordRuns != 0 || rep.Reused != len(want) {
					t.Errorf("%s: %d test runs, %d recording runs, %d reused; want 0, 0, %d", step, rep.TestRuns, rep.RecordRuns, rep.Reused, len(want))
				}
				sameStatus(t, step, want, got)
				for k, w := range want {
					if g := got[k]; g.KilledBy != w.KilledBy || !slices.Equal(g.Tests, w.Tests) {
						t.Errorf("%s: %s: killed by %q of %q, want %q of %q", step, key(g), g.KilledBy, g.Tests, w.KilledBy, w.Tests)
					}
				}
			}
			b.f.takeRuns()
			seeded := b.config()
			seeded.CacheDir, seeded.CacheSeedDir = filepath.Join(t.TempDir(), "own"), a.cacheDir
			before := snapshot(t, a.cacheDir)
			reusesAll("b with the cache of a as the seed", seeded)
			if !maps.Equal(snapshot(t, a.cacheDir), before) {
				t.Error("b wrote to the seed")
			}
			b.cacheDir = a.cacheDir
			reusesAll("b with the cache of a", b.config())

			b.fitToggle(tt.pkg, "b after changing its dependency", tt.file, tt.old, tt.new, true)
			if shared {
				// The dependency of a has changed too, in the same way.
				a.f.test(tt.pkg, "TestFit").covers = []string{"Fit", "Other"}
				rep, _ := a.run()
				expectRuns(t, "a after changing the shared dependency", rep, 0, 0, 0)
				// With the files of the first run, its results are used again.
				a.edit(tt.file, tt.new, tt.old)
				rep, got := a.run()
				expectRuns(t, "a after changing the shared dependency back", rep, 0, 0, 0)
				sameStatus(t, "a after changing the shared dependency back", want, got)
				return
			}
			rep, got := a.run()
			expectRuns(t, "a after changing the dependency of b", rep, 0, 0, 0)
			sameStatus(t, "a after changing the dependency of b", want, got)
		})
	}
}

// sharedLibFile returns the path, relative to b, of inner.go in the directory that the go.mod files of
// both a and b point to with an absolute path. It checks that this directory is in neither of them.
func sharedLibFile(t *testing.T, a, b *fakeEnv) string {
	t.Helper()
	out, err := exec.Command("go", "-C", b.dir, "list", "-m", "-f", "{{.Replace.Path}}", "example.com/lib").Output()
	if err != nil {
		t.Fatal(err)
	}
	lib := filepath.FromSlash(strings.TrimSpace(string(out)))
	if !filepath.IsAbs(lib) || strings.HasPrefix(lib, a.dir) || strings.HasPrefix(lib, b.dir) {
		t.Fatalf("replace points to %s, want an absolute path outside %s and %s", lib, a.dir, b.dir)
	}
	rel, err := filepath.Rel(b.dir, filepath.Join(lib, "inner", "inner.go"))
	if err != nil {
		t.Fatal(err)
	}
	return rel
}

// TestModulesOfReplace checks that the path of a directory that replace points to is left out, and
// that the path and version of a module that replace points to are not.
func TestModulesOfReplace(t *testing.T) {
	modules := func(module string) []string {
		t.Helper()
		var p listedPkg
		if err := json.Unmarshal([]byte(`{"ImportPath": "example.com/lib", "Module": `+module+`}`), &p); err != nil {
			t.Fatal(err)
		}
		return modulesOf(map[string]*listedPkg{p.ImportPath: &p}, []string{p.ImportPath})
	}
	for _, tt := range []struct{ module, want string }{
		{`{"Path": "example.com/lib", "Version": "v1.0.0"}`, "example.com/lib v1.0.0"},
		{`{"Path": "example.com/lib", "Version": "v1.0.0", "Replace": {"Path": "./lib"}}`, "example.com/lib v1.0.0 => (local)"},
		{`{"Path": "example.com/lib", "Version": "v1.0.0", "Replace": {"Path": "C:/a/lib"}}`, "example.com/lib v1.0.0 => (local)"},
		{`{"Path": "example.com/lib", "Version": "v1.0.0", "Replace": {"Path": "/b/lib"}}`, "example.com/lib v1.0.0 => (local)"},
		{`{"Path": "example.com/lib", "Version": "v1.0.0", "Replace": {"Path": "example.com/fork", "Version": "v1.2.0"}}`, "example.com/lib v1.0.0 => example.com/fork v1.2.0"},
	} {
		if got := modules(tt.module); !slices.Equal(got, []string{tt.want}) {
			t.Errorf("%s: got %q, want %q", tt.module, got, tt.want)
		}
	}
}

// TestRunCacheFileFlags checks that, with -modfile or -overlay in GOFLAGS, a run neither uses the
// previous results nor saves its own, also with NoReuse, and that a warning says so. Without a cache
// directory there is nothing to warn about.
func TestRunCacheFileFlags(t *testing.T) {
	parallelRun(t)
	c := newFakeEnv(t, map[string]string{
		"go.mod":    "module example.com/ff\n\ngo 1.22\n",
		"a.go":      "package ff\n\nfunc Less(a, b int) bool { return a < b }\n",
		"a_test.go": "package ff\n\nimport \"testing\"\n\nfunc TestLess(t *testing.T) {\n\tif !Less(1, 2) {\n\t\tt.Fatal()\n\t}\n}\n",
	}, map[string][]*fakeTest{"example.com/ff": {{name: "TestLess", covers: []string{"Less"}}}})
	goflags := ""
	c.f.env = func(context.Context, string, ...string) (map[string]string, error) {
		return map[string]string{"GOVERSION": "go1.fake", "GOFLAGS": goflags}, nil
	}
	c.run()
	saved := snapshot(t, c.cacheDir)

	for _, tt := range []struct{ goflags, flag string }{
		{"-modfile=other.mod", "-modfile"},
		{"-tags=x '--overlay=C:/my dir/overlay.json'", "-overlay"},
	} {
		goflags = tt.goflags
		for _, noReuse := range []bool{false, false, true} {
			cfg := c.config()
			cfg.NoReuse = noReuse
			rep, _ := c.runConfig(cfg)
			if firstRuns(rep) != 5 || rep.Reused != 0 {
				t.Errorf("%s (NoReuse %t): test runs = %d, reused = %d, want 5 and 0", goflags, noReuse, firstRuns(rep), rep.Reused)
			}
			if len(rep.Warnings) != 1 || !strings.HasPrefix(rep.Warnings[0], "GOFLAGS contains "+tt.flag+",") {
				t.Errorf("%s (NoReuse %t): warnings = %q", goflags, noReuse, rep.Warnings)
			}
			if now := snapshot(t, c.cacheDir); !maps.Equal(now, saved) {
				t.Errorf("%s (NoReuse %t): the files in the cache changed", goflags, noReuse)
			}
		}
	}
	cfg := c.config()
	cfg.CacheDir = ""
	if rep, _ := c.runConfig(cfg); len(rep.Warnings) != 0 {
		t.Errorf("without a cache directory: warnings = %q", rep.Warnings)
	}

	goflags = ""
	rep, _ := c.run()
	expectRuns(t, "without the flags again", rep, 0, 0, 0)
}

func TestFileFlag(t *testing.T) {
	for _, tt := range []struct{ goflags, want string }{
		{"", ""},
		{"  ", ""},
		{"-modfile=a.mod", "-modfile"},
		{"--modfile=a.mod", "-modfile"},
		{"-modfile", "-modfile"},
		{"-overlay=o.json", "-overlay"},
		{"--overlay=o.json", "-overlay"},
		{"-overlay", "-overlay"},
		{"-race\t-overlay=o.json", "-overlay"},
		{`-race "-modfile=C:\my dir\a.mod" -v`, "-modfile"},
		{`'-tags=a b' '-overlay=o.json'`, "-overlay"},
		{`"-modfile=a.mod`, "-modfile"}, // go rejects this
		{"-mod=mod -modcacherw -tags=overlay,modfile", ""},
		{"-ldflags=-overlay", ""},
		{`"-ldflags=-s -overlay=o.json"`, ""},         // one flag
		{`-ldflags="-s -overlay=o.json"`, "-overlay"}, // a quote inside a flag is an ordinary character
	} {
		if got := fileFlag(tt.goflags); got != tt.want {
			t.Errorf("fileFlag(%q) = %q, want %q", tt.goflags, got, tt.want)
		}
	}
}
