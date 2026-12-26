package filecontent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/SiriusScan/app-agent/internal/modules"
)

const (
	unsafeLogin = `(?i)^\s*PermitRootLogin\s+yes`
	safeLogin   = `(?i)^\s*PermitRootLogin\s+no\s*$`
	matchBlock  = `(?i)^\s*Match\s`
	include     = `(?i)^\s*Include\s`
)

func TestFileContentClean(t *testing.T) {
	dir := t.TempDir()
	tests := []struct {
		name    string
		content string
		config  modules.StepConfig
		matched bool
		clean   bool
	}{
		{"safe line", "Port 22\r\nPermitRootLogin no\r\n", modules.StepConfig{"clean_regex": safeLogin}, false, true},
		{"unsafe line", "PermitRootLogin yes\n", modules.StepConfig{"clean_regex": safeLogin}, true, false},
		{"both lines", "PermitRootLogin no\nPermitRootLogin yes\n", modules.StepConfig{"clean_regex": safeLogin}, true, false},
		{"line removed", "Port 22\n", modules.StepConfig{"clean_regex": safeLogin}, false, false},
		{"empty file", "", modules.StepConfig{"clean_regex": ".*"}, false, false},
		{"empty file, multiline", "", modules.StepConfig{"clean_regex": ".*", "multiline": true}, false, false},
		{"no clean_regex", "PermitRootLogin no\n", modules.StepConfig{}, false, false},
		{"invalid clean_regex", "PermitRootLogin no\n", modules.StepConfig{"clean_regex": "("}, false, false},
		{"safe above the block", "PermitRootLogin no\nMatch User a\n", modules.StepConfig{"clean_regex": safeLogin, "clean_before": matchBlock}, false, true},
		{"safe only in the block", "Port 22\nMatch User a\nPermitRootLogin no\n", modules.StepConfig{"clean_regex": safeLogin, "clean_before": matchBlock}, false, false},
		{"unsafe in the block", "PermitRootLogin no\nMatch User a\nPermitRootLogin yes\n", modules.StepConfig{"clean_regex": safeLogin, "clean_before": matchBlock}, true, false},
		{"no block", "PermitRootLogin no\n", modules.StepConfig{"clean_regex": safeLogin, "clean_before": matchBlock}, false, true},
		{"invalid clean_before", "PermitRootLogin no\n", modules.StepConfig{"clean_regex": safeLogin, "clean_before": "("}, false, false},
		{"clean_before of another type", "PermitRootLogin no\n", modules.StepConfig{"clean_regex": safeLogin, "clean_before": nil}, false, false},
		{"clean_unless matches nothing", "PermitRootLogin no\n", modules.StepConfig{"clean_regex": safeLogin, "clean_unless": include}, false, true},
		{"clean_unless matches", "Include x\nPermitRootLogin no\n", modules.StepConfig{"clean_regex": safeLogin, "clean_unless": include}, false, false},
		{"clean_unless matches after clean_before", "PermitRootLogin no\nMatch User a\nInclude x\n", modules.StepConfig{"clean_regex": safeLogin, "clean_before": matchBlock, "clean_unless": include}, false, false},
		{"clean_unless does not hide a finding", "PermitRootLogin yes\nInclude x\n", modules.StepConfig{"clean_regex": safeLogin, "clean_unless": include}, true, false},
		{"invalid clean_unless", "PermitRootLogin no\n", modules.StepConfig{"clean_regex": safeLogin, "clean_unless": "("}, false, false},
		{"empty clean_unless", "PermitRootLogin no\n", modules.StepConfig{"clean_regex": safeLogin, "clean_unless": ""}, false, false},
		{"clean_unless of another type", "PermitRootLogin no\n", modules.StepConfig{"clean_regex": safeLogin, "clean_unless": []any{include}}, false, false},
		{"clean_unless without a value", "PermitRootLogin no\n", modules.StepConfig{"clean_regex": safeLogin, "clean_unless": nil}, false, false},
		{"multiline, clean_unless on a later line", "PermitRootLogin no\nInclude x\n", modules.StepConfig{"clean_regex": "(?m)" + safeLogin, "clean_unless": include, "multiline": true}, false, false},
		{"multiline, clean_unless over two lines", "PermitRootLogin no\nA\nB\n", modules.StepConfig{"clean_regex": "(?m)" + safeLogin, "clean_unless": `A\nB`, "multiline": true}, false, false},
		{"multiline, above the block", "PermitRootLogin no\nMatch User a\n", modules.StepConfig{"clean_regex": "(?m)" + safeLogin, "clean_before": "(?m)" + matchBlock, "multiline": true}, false, true},
		{"multiline, in the block", "Port 22\nMatch User a\nPermitRootLogin no\n", modules.StepConfig{"clean_regex": "(?m)" + safeLogin, "clean_before": "(?m)" + matchBlock, "multiline": true}, false, false},
		{"line too long to read", "PermitRootLogin no\n" + strings.Repeat("x", 70*1024), modules.StepConfig{"clean_regex": safeLogin}, false, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.config["path"] = filepath.Join(dir, "sshd_config")
			tt.config["regex"] = unsafeLogin
			if err := os.WriteFile(tt.config.GetString("path"), []byte(tt.content), 0600); err != nil {
				t.Fatal(err)
			}
			result, err := (&FileContentModule{}).Execute(context.Background(), tt.config)
			if err != nil {
				t.Fatal(err)
			}
			if result.Matched != tt.matched || result.Clean != tt.clean {
				t.Errorf("matched=%v clean=%v, want %v and %v (error %q)", result.Matched, result.Clean, tt.matched, tt.clean, result.Error)
			}
		})
	}
}

func TestFileContentUnreadableIsNotClean(t *testing.T) {
	dir := t.TempDir()
	write := func(name, content string, mode os.FileMode) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(content), mode); err != nil {
			t.Fatal(err)
		}
		return path
	}

	paths := map[string]string{
		"directory": dir,
		"missing":   filepath.Join(dir, "missing"),
		"too large": write("large", strings.Repeat("PermitRootLogin no\n", DefaultMaxFileSize/19+1), 0600),
	}
	if os.Geteuid() > 0 {
		paths["unreadable"] = write("unreadable", "PermitRootLogin no\n", 0)
	}
	for name, path := range paths {
		t.Run(name, func(t *testing.T) {
			result, err := (&FileContentModule{}).Execute(context.Background(), modules.StepConfig{
				"path": path, "regex": unsafeLogin, "clean_regex": safeLogin,
			})
			if err != nil {
				t.Fatal(err)
			}
			if result.Clean || result.Matched || result.Error == "" {
				t.Errorf("want only an error, got %+v", result)
			}
		})
	}
}

// The answer for a relative path depends on the working directory, which the
// check's context does not name.
func TestFileContentRelativePathIsNotClean(t *testing.T) {
	t.Chdir(t.TempDir())
	if err := os.WriteFile("sshd_config", []byte("PermitRootLogin no\n"), 0600); err != nil {
		t.Fatal(err)
	}
	result, err := (&FileContentModule{}).Execute(context.Background(), modules.StepConfig{
		"path": "sshd_config", "regex": unsafeLogin, "clean_regex": safeLogin,
	})
	if err != nil || result.Error != "" {
		t.Fatalf("%v %+v", err, result)
	}
	if result.Clean {
		t.Error("a relative path must not be clean")
	}
}
