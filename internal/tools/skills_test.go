package tools

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func callWithWorkdir(name, input, workdir string) Call {
	call := mustCall(name, input)
	call.Workdir = workdir
	return call
}

func TestFileToolsUseWorkdir(t *testing.T) {
	base := t.TempDir()
	roots := []string{filepath.Join(base, "work-a"), filepath.Join(base, "work-b")}
	for i, root := range roots {
		if err := os.MkdirAll(filepath.Join(root, "skills", "shared"), 0o700); err != nil {
			t.Fatal(err)
		}
		body := fmt.Sprintf("from-%c", 'a'+i)
		if err := os.WriteFile(filepath.Join(root, "skills", "shared", "SKILL.md"), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	executor := NewExecutor(0)
	for i, root := range roots {
		res, err := executor.Execute(context.Background(), callWithWorkdir(toolReadFile,
			`{"file_path":"${KHA_WORKDIR}/skills/shared/SKILL.md","offset":1,"limit":1}`, root))
		if err != nil || res.IsError {
			t.Fatalf("read %d: result=%+v err=%v", i, res, err)
		}
		want := fmt.Sprintf("from-%c", 'a'+i)
		if !strings.Contains(onlyText(t, res.Content), want) {
			t.Fatalf("read %d did not use its workdir: %s", i, onlyText(t, res.Content))
		}
	}

	res, err := executor.Execute(context.Background(), callWithWorkdir(toolWriteFile,
		`{"file_path":"notes/new.txt","content":"new-a"}`, roots[0]))
	if err != nil || res.IsError {
		t.Fatalf("relative write: result=%+v err=%v", res, err)
	}
	if body, err := os.ReadFile(filepath.Join(roots[0], "notes", "new.txt")); err != nil || string(body) != "new-a" {
		t.Fatalf("relative write = %q, %v", body, err)
	}
	if _, err := os.Stat(filepath.Join(roots[1], "notes", "new.txt")); !os.IsNotExist(err) {
		t.Fatalf("write crossed workdirs: %v", err)
	}

	res, err = executor.Execute(context.Background(), callWithWorkdir(toolEditFile,
		`{"file_path":"skills/shared/SKILL.md","old_string":"from-a","new_string":"edited-a"}`, roots[0]))
	if err != nil || res.IsError {
		t.Fatalf("relative edit: result=%+v err=%v", res, err)
	}
	if body, err := os.ReadFile(filepath.Join(roots[0], "skills", "shared", "SKILL.md")); err != nil || string(body) != "edited-a" {
		t.Fatalf("relative edit = %q, %v", body, err)
	}
	if body, err := os.ReadFile(filepath.Join(roots[1], "skills", "shared", "SKILL.md")); err != nil || string(body) != "from-b" {
		t.Fatalf("edit changed another workdir: %q, %v", body, err)
	}
}

func TestFileToolsRejectWorkdirEscape(t *testing.T) {
	for _, filePath := range []string{"${KHA_WORKDIR}/../escaped.txt", "../escaped.txt"} {
		root := t.TempDir()
		res, err := NewExecutor(0).Execute(context.Background(), callWithWorkdir(toolWriteFile,
			fmt.Sprintf(`{"file_path":%q,"content":"bad"}`, filePath), root))
		if err != nil {
			t.Fatal(err)
		}
		if !res.IsError || !strings.Contains(onlyText(t, res.Content), "escapes its root") {
			t.Fatalf("escape %q result = %+v", filePath, res)
		}
		if _, err := os.Stat(filepath.Join(filepath.Dir(root), "escaped.txt")); !os.IsNotExist(err) {
			t.Fatalf("escape %q wrote outside the workdir: %v", filePath, err)
		}
	}
}

func TestResolveWorkdirPath(t *testing.T) {
	root := t.TempDir()
	absolute := filepath.Join(filepath.VolumeName(root)+string(filepath.Separator), "mnt", "agents", "skills", "a", "SKILL.md")
	tests := []struct {
		path string
		want string
	}{
		{path: workdirReference, want: root},
		{path: "${KHA_WORKDIR}/skills/a/../b", want: filepath.Join(root, "skills", "b")},
		{path: "skills/a", want: filepath.Join(root, "skills", "a")},
		{path: absolute, want: absolute},
		{path: "${KHA_WORKDIR}-other/file", want: filepath.Join(root, "${KHA_WORKDIR}-other", "file")},
		{path: "$HOME/skills/a", want: filepath.Join(root, "$HOME", "skills", "a")},
	}
	for _, tt := range tests {
		mapped, err := resolveWorkdirPath(tt.path, root)
		if err != nil || mapped != tt.want {
			t.Errorf("resolveWorkdirPath(%q) = %q, %v; want %q", tt.path, mapped, err, tt.want)
		}
	}
}

func TestShellWorkdirEnv(t *testing.T) {
	skipOnWindows(t)
	t.Setenv("KHA_WORKDIR", "ambient-root")
	workdir := filepath.Join(t.TempDir(), "private work")
	if err := os.MkdirAll(filepath.Join(workdir, "skills", "shared"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workdir, "skills", "shared", "SKILL.md"), []byte("private-body"), 0o600); err != nil {
		t.Fatal(err)
	}
	executor := NewExecutor(0)
	res, err := executor.Execute(context.Background(), callWithWorkdir(toolShell,
		`{"command":"printf '%s\\n' \"$KHA_WORKDIR\"; cat skills/shared/SKILL.md"}`, workdir))
	if err != nil || res.IsError {
		t.Fatalf("shell: result=%+v err=%v", res, err)
	}
	text := onlyText(t, res.Content)
	if !strings.Contains(text, workdir+"\n") || !strings.Contains(text, "private-body") {
		t.Fatalf("shell did not use the workdir: %q", text)
	}
	if got := os.Getenv("KHA_WORKDIR"); got != "ambient-root" {
		t.Fatalf("shell changed the process environment: %q", got)
	}

	res, err = executor.Execute(context.Background(), mustCall(toolShell,
		`{"command":"printf '%s' \"$KHA_WORKDIR\""}`))
	if err != nil || res.IsError || onlyText(t, res.Content) != "ambient-root" {
		t.Fatalf("shell without a workdir changed existing behavior: result=%+v err=%v", res, err)
	}
}

func TestV2ToolsUseWorkdir(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "skills", "shared"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "skills", "shared", "SKILL.md"), []byte("skill-hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ex := NewExecutor(0)

	// read with ${KHA_WORKDIR}
	res, err := ex.Execute(t.Context(), callWithWorkdir(toolRead, `{"file_path":"${KHA_WORKDIR}/skills/shared/SKILL.md"}`, root))
	if err != nil || res.IsError || !strings.Contains(onlyText(t, res.Content), "skill-hello") {
		t.Fatalf("read workdir: res=%+v err=%v", res, err)
	}

	// write with relative path
	res, err = ex.Execute(t.Context(), callWithWorkdir(toolWrite, `{"file_path":"notes/a.txt","content":"alpha\n"}`, root))
	if err != nil || res.IsError {
		t.Fatalf("write workdir: res=%+v err=%v", res, err)
	}

	// edit with ${KHA_WORKDIR}
	res, err = ex.Execute(t.Context(), callWithWorkdir(toolEdit, `{"file_path":"${KHA_WORKDIR}/notes/a.txt","old_string":"alpha","new_string":"beta"}`, root))
	if err != nil || res.IsError {
		t.Fatalf("edit workdir: res=%+v err=%v", res, err)
	}

	// glob and grep defaulting to Workdir and accepting ${KHA_WORKDIR}
	res, err = ex.Execute(t.Context(), callWithWorkdir(toolGlob, `{"pattern":"**/*.md"}`, root))
	if err != nil || res.IsError || onlyText(t, res.Content) != "skills/shared/SKILL.md" {
		t.Fatalf("glob default workdir: res=%+v err=%v", res, err)
	}
	res, err = ex.Execute(t.Context(), callWithWorkdir(toolGrep, `{"pattern":"beta","path":"${KHA_WORKDIR}/notes"}`, root))
	if err != nil || res.IsError || onlyText(t, res.Content) != "a.txt" {
		t.Fatalf("grep workdir: res=%+v err=%v", res, err)
	}

	// Escape rejected on v2 read/glob/grep
	for _, call := range []Call{
		callWithWorkdir(toolRead, `{"file_path":"${KHA_WORKDIR}/../escape.txt"}`, root),
		callWithWorkdir(toolGlob, `{"pattern":"*","path":"../outside"}`, root),
		callWithWorkdir(toolGrep, `{"pattern":"x","path":"${KHA_WORKDIR}/../outside"}`, root),
	} {
		res, err := ex.Execute(t.Context(), call)
		if err != nil || !res.IsError || !strings.Contains(onlyText(t, res.Content), "escapes its root") {
			t.Fatalf("escape %s: res=%+v err=%v", call.Name, res, err)
		}
	}
}
