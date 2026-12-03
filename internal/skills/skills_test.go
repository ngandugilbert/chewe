package skills

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestLoadReadsEveryField(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "pdf-tools")
	write(t, filepath.Join(dir, FileName), "---\r\n"+
		"name: pdf-tools\r\n"+
		"description: Fill PDF forms. Use when: the owner sends a form\r\n"+ // unquoted ": " must still parse
		"license: MIT\r\n"+
		"compatibility: needs python3\r\n"+
		"allowed-tools: Bash(python:*) Read\r\n"+
		"argument-hint: <file>\r\n"+
		"disable-model-invocation: true\r\n"+
		"---\r\n\r\n# PDF\r\nRun {baseDir}/scripts/fill.py\r\n")
	write(t, filepath.Join(dir, "scripts", "fill.py"), "print(1)")
	write(t, filepath.Join(dir, "references", "forms.md"), "forms")
	write(t, filepath.Join(dir, ".git", "HEAD"), "x") // hidden: not a resource

	s, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	if s.Name != "pdf-tools" || s.Description != "Fill PDF forms. Use when: the owner sends a form" || s.License != "MIT" ||
		s.Compat != "needs python3" || s.AllowedTools != "Bash(python:*) Read" || s.ArgumentHint != "<file>" {
		t.Fatalf("fields: %+v", s)
	}
	if !s.UserInvocable || s.ModelInvocable {
		t.Errorf("invocation: user=%v model=%v", s.UserInvocable, s.ModelInvocable)
	}
	if len(s.Warnings) != 0 || !s.Usable() {
		t.Errorf("warnings %v usable %v", s.Warnings, s.Usable())
	}

	act, err := Activate(s)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`<skill_content name="pdf-tools">`, "Run " + dir + string(filepath.Separator) + "scripts", "scripts/fill.py", "references/forms.md", "</skill_content>"} {
		if !strings.Contains(strings.ReplaceAll(act, "/", string(filepath.Separator)), strings.ReplaceAll(want, "/", string(filepath.Separator))) {
			t.Errorf("activation lacks %q:\n%s", want, act)
		}
	}
	if strings.Contains(act, "HEAD") || strings.Contains(act, "name: pdf-tools") {
		t.Errorf("activation has hidden files or front matter:\n%s", act)
	}
}

func TestLoadLeniency(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "folder", FileName), "---\nname: Other_Name\ndescription: x\n---\nbody")
	s, err := Load(filepath.Join(root, "folder"))
	if err != nil || len(s.Warnings) == 0 {
		t.Errorf("a bad name should warn, not fail: %v %v", err, s.Warnings)
	}
	write(t, filepath.Join(root, "noname", FileName), "---\ndescription: uses the folder name\n---\n")
	if s, _ := Load(filepath.Join(root, "noname")); s.Name != "noname" {
		t.Errorf("name = %q", s.Name)
	}
	for name, content := range map[string]string{
		"nodesc":    "---\nname: nodesc\n---\nbody",
		"nofront":   "# just markdown",
		"unclosed":  "---\nname: x\ndescription: y\n",
		"badyaml":   "---\nname: [unclosed\ndescription: {\n---\n",
		"emptydesc": "---\nname: emptydesc\ndescription: \"\"\n---\n",
	} {
		write(t, filepath.Join(root, name, FileName), content)
		if _, err := Load(filepath.Join(root, name)); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
}

func TestGating(t *testing.T) {
	root := t.TempDir()
	other := "linux"
	if runtime.GOOS == "linux" {
		other = "darwin"
	}
	t.Setenv("CHEWE_SKILL_TEST_SET", "1")
	cases := map[string]struct {
		front string
		ok    bool
	}{
		"plain":       {"", true},
		"wrong-os":    {"os: [" + other + "]\n", false},
		"this-os":     {"os: [" + runtime.GOOS + "]\n", true},
		"missing-bin": {"metadata: {\"openclaw\": {\"requires\": {\"bins\": [\"chewe-no-such-bin\"]}}}\n", false},
		"env-set":     {"requires:\n  env: [CHEWE_SKILL_TEST_SET]\n", true},
		"env-unset":   {"requires:\n  env: [CHEWE_SKILL_TEST_UNSET]\n", false},
		"json-string": {"metadata:\n  openclaw: '{\"requires\":{\"env\":[\"CHEWE_SKILL_TEST_UNSET\"]}}'\n", false},
		"any-bin":     {"metadata:\n  chewe:\n    requires:\n      anyBins: [chewe-no-such-bin, go]\n", true},
	}
	for name, c := range cases {
		write(t, filepath.Join(root, name, FileName), "---\nname: "+name+"\ndescription: d\n"+c.front+"---\n")
		s, err := Load(filepath.Join(root, name))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if (s.Unavailable == "") != c.ok {
			t.Errorf("%s: unavailable=%q, want ok=%v", name, s.Unavailable, c.ok)
		}
	}
}

func TestDiscoverPrecedenceAndDepth(t *testing.T) {
	ws, shared := t.TempDir(), t.TempDir()
	write(t, filepath.Join(ws, "review", FileName), "---\nname: review\ndescription: mine\n---\n")
	write(t, filepath.Join(shared, "review", FileName), "---\nname: review\ndescription: theirs\n---\n")
	write(t, filepath.Join(shared, "group", "deep", "nested", FileName), "---\nname: nested\ndescription: n\n---\n")
	write(t, filepath.Join(shared, ".hidden", "x", FileName), "---\nname: hidden\ndescription: h\n---\n")
	write(t, filepath.Join(shared, "node_modules", "y", FileName), "---\nname: nm\ndescription: h\n---\n")
	write(t, filepath.Join(shared, "broken", FileName), "no front matter")

	all, problems := Discover([]Root{{Dir: ws, Source: "workspace"}, {Dir: shared, Source: "shared"}, {Dir: filepath.Join(ws, "missing")}})
	var got []string
	for _, s := range all {
		got = append(got, s.Name+"/"+s.Source+"/"+s.Status())
	}
	want := "nested/shared/on,review/workspace/on,review/shared/hidden by review"
	if strings.Join(got, ",") != want {
		t.Errorf("got %v\nwant %s", got, want)
	}
	if len(problems) != 1 || !strings.Contains(problems[0].Path, "broken") {
		t.Errorf("problems = %v", problems)
	}
}

func TestReadFileStaysInside(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "s")
	write(t, filepath.Join(dir, FileName), "---\nname: s\ndescription: d\n---\n")
	write(t, filepath.Join(dir, "ref.md"), "inside")
	write(t, filepath.Join(root, "secret.txt"), "outside")
	s, _ := Load(dir)
	if got, err := ReadFile(s, "ref.md"); err != nil || got != "inside" {
		t.Errorf("ref.md = %q %v", got, err)
	}
	for _, bad := range []string{"../secret.txt", "..", filepath.Join(root, "secret.txt"), "."} {
		if _, err := ReadFile(s, bad); err == nil {
			t.Errorf("%q should be refused", bad)
		}
	}
	if err := os.Symlink(filepath.Join(root, "secret.txt"), filepath.Join(dir, "link.txt")); err == nil {
		if got, err := ReadFile(s, "link.txt"); err == nil {
			t.Errorf("symlink out of the skill was followed: %q", got)
		}
	}
}

func TestExpand(t *testing.T) {
	cases := []struct{ tmpl, args, want string }{
		{"Fix issue $ARGUMENTS now", "#12 fast", "Fix issue #12 fast now"},
		{"From $1 to $2 (${ARGUMENTS})", "a b", "From a to b (a b)"},
		{"Missing $3.", "a", "Missing ."},
		{"No placeholders", "extra words", "No placeholders\n\nARGUMENTS: extra words"},
		{"No placeholders", "", "No placeholders"},
	}
	for _, c := range cases {
		if got := Expand(c.tmpl, c.args); got != c.want {
			t.Errorf("Expand(%q, %q) = %q, want %q", c.tmpl, c.args, got, c.want)
		}
	}
}

func TestParseDoc(t *testing.T) {
	d, err := ParseDoc("# Review the diff\n\nLook at $ARGUMENTS")
	if err != nil || d.Description != "Review the diff" || !strings.HasPrefix(d.Body, "# Review") {
		t.Errorf("plain doc: %+v %v", d, err)
	}
	d, err = ParseDoc("---\ndescription: Commit staged work\nargument-hint: [message]\n---\nWrite a commit")
	if err != nil || d.Description != "Commit staged work" || d.ArgumentHint != "[message]" || d.Body != "Write a commit" {
		t.Errorf("front matter doc: %+v %v", d, err)
	}
}

func TestValidName(t *testing.T) {
	for name, want := range map[string]bool{"pdf": true, "a-b-1": true, "-a": false, "a-": false, "a--b": false, "A": false, strings.Repeat("a", 65): false} {
		if ValidName(name) != want {
			t.Errorf("ValidName(%q) != %v", name, want)
		}
	}
}
