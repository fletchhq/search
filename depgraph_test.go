package search_test

import (
	"os"
	"os/exec"
	"regexp"
	"strings"
	"testing"
)

const (
	self       = "fletch.page/search"
	fletchRoot = "fletch.page"
)

func goOut(t *testing.T, args ...string) string {
	t.Helper()
	cmd := exec.Command("go", args...)
	cmd.Env = append(os.Environ(), "GOWORK=off", "CGO_ENABLED=0")
	out, err := cmd.Output()
	if err != nil {
		stderr := ""
		if ee, ok := err.(*exec.ExitError); ok {
			stderr = string(ee.Stderr)
		}
		t.Fatalf("go %s: %v\n%s", strings.Join(args, " "), err, stderr)
	}
	return string(out)
}

// imports lists the non-test dependencies of one package as
// importPath|standard|modulePath rows.
func imports(t *testing.T, pkg string) [][3]string {
	t.Helper()
	out := goOut(t, "list", "-deps", "-f", "{{.ImportPath}}|{{.Standard}}|{{with .Module}}{{.Path}}{{end}}", pkg)
	var rows [][3]string
	for line := range strings.Lines(out) {
		f := strings.Split(strings.TrimSpace(line), "|")
		if len(f) == 3 {
			rows = append(rows, [3]string{f[0], f[1], f[2]})
		}
	}
	if len(rows) == 0 {
		t.Fatalf("go list -deps %s listed nothing", pkg)
	}
	return rows
}

func TestRootIsStdlibOnly(t *testing.T) {
	for _, r := range imports(t, self) {
		if r[1] != "true" && r[0] != self {
			t.Errorf("root search depends on %s (module %q)", r[0], r[2])
		}
	}
}

func TestSearchtestIsStdlibOnly(t *testing.T) {
	for _, r := range imports(t, self+"/searchtest") {
		if r[1] != "true" && !strings.HasPrefix(r[0], self) {
			t.Errorf("searchtest depends on %s (module %q)", r[0], r[2])
		}
	}
}

func TestMeilisearchIsStdlibOnly(t *testing.T) {
	for _, r := range imports(t, self+"/meilisearch") {
		if r[1] != "true" && !strings.HasPrefix(r[0], self) {
			t.Errorf("meilisearch depends on %s (module %q)", r[0], r[2])
		}
	}
}

func TestSubpackageBoundaries(t *testing.T) {
	forbidden := map[string][]string{
		self + "/nock":        {self + "/meilisearch", self + "/quiver", fletchRoot + "/quiver"},
		self + "/meilisearch": {self + "/nock", self + "/quiver", fletchRoot + "/nock", fletchRoot + "/quiver"},
		self + "/quiver":      {self + "/nock", self + "/meilisearch", fletchRoot + "/nock"},
	}
	for pkg, banned := range forbidden {
		for _, r := range imports(t, pkg) {
			for _, b := range banned {
				if r[0] == b || strings.HasPrefix(r[0], b+"/") {
					t.Errorf("%s must not depend on %s", pkg, r[0])
				}
			}
		}
	}
}

func TestNoUpwardDependenciesOnMetaModule(t *testing.T) {
	for _, pkg := range strings.Fields(goOut(t, "list", "-deps", "./...")) {
		if pkg == fletchRoot {
			t.Errorf("depends on the %s meta-module", fletchRoot)
		}
	}
}

func TestGoModHasNoRootRequireOrReplace(t *testing.T) {
	b, err := os.ReadFile("go.mod")
	if err != nil {
		t.Fatal(err)
	}
	if regexp.MustCompile(`(?m)^\s*` + regexp.QuoteMeta(fletchRoot) + `\s+v`).Match(b) {
		t.Errorf("go.mod requires the %s meta-module", fletchRoot)
	}
	if regexp.MustCompile(`(?m)^replace\b`).Match(b) {
		t.Error("go.mod has a replace directive")
	}
}
