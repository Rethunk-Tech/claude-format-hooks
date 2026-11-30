package dispatch

import (
	"path/filepath"
	"testing"

	"github.com/go-quicktest/qt"
)

func TestResolveExtensionFallsBackToPathExtension(t *testing.T) {
	cases := []struct {
		path string
		want string
	}{
		{"config.json", ".json"},
		{"config.JSON", ".json"},
		{"script.zsh", ".zsh"},
		{"notes.example", ".example"},
		{"config.jsonc.sample", ".sample"},
		{"README", ""},
		{"", ""},
		{filepath.Join("nested.dir", "notes.UNKNOWN"), ".UNKNOWN"},
	}
	for _, tc := range cases {
		qt.Check(t, qt.Equals(ResolveExtension(tc.path), tc.want), qt.Commentf("path=%q", tc.path))
	}
}

func TestResolveExtensionPrefersLongestRegisteredSuffix(t *testing.T) {
	cases := []struct {
		path string
		want string
	}{
		{"fixture.tftest.hcl", ".tftest.hcl"},
		{"fixture.TFQUERY.HCL", ".tfquery.hcl"},
		{"fixture.tf.json", ".json"},
		{"config.yaml.example", ".yaml.example"},
	}
	for _, tc := range cases {
		qt.Check(t, qt.Equals(ResolveExtension(tc.path), tc.want), qt.Commentf("path=%q", tc.path))
	}
}

func FuzzResolveExtension(f *testing.F) {
	f.Add("foo.go")
	f.Add("foo.json")
	f.Add("foo.json.example")
	f.Add("go.mod")
	f.Add("go.work")
	f.Add(".bashrc")
	f.Add("Makefile")
	f.Add("foo.tar.gz")
	f.Add("file.min.js")
	f.Add("package-lock.json")
	f.Add("")
	f.Add("foo.")
	f.Add(".")
	f.Add("..")
	f.Add("a.b.c.d")
	f.Fuzz(func(t *testing.T, path string) {
		got := ResolveExtension(path)
		if got == "" {
			return
		}
		if got[0] != '.' {
			t.Fatalf("ResolveExtension(%q) = %q; want empty or '.' prefix", path, got)
		}
	})
}
