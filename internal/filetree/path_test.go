package filetree

import "testing"

func TestCleanRelativeRejectsEscapes(t *testing.T) {
	for _, name := range []string{"../secret", "/absolute", `C:\\secret`, ".", ""} {
		if _, err := CleanRelative(name); err == nil {
			t.Fatalf("CleanRelative(%q) succeeded", name)
		}
	}
	if got, err := CleanRelative("dir/../file.txt"); err != nil || got != "file.txt" {
		t.Fatalf("CleanRelative = %q, %v", got, err)
	}
}

func TestCleanSymlinkTargetRejectsEscapes(t *testing.T) {
	if _, err := CleanSymlinkTarget("dir/link", "../../secret"); err == nil {
		t.Fatal("escaping link target succeeded")
	}
	if got, err := CleanSymlinkTarget("dir/link", "../file"); err != nil || got != "../file" {
		t.Fatalf("CleanSymlinkTarget = %q, %v", got, err)
	}
}

func TestMatchExcluded(t *testing.T) {
	patterns := []string{".git", "*.log", "build/*"}
	for _, name := range []string{".git", "src/debug.log", "build/output"} {
		if !MatchExcluded(name, patterns) {
			t.Fatalf("%q was not excluded", name)
		}
	}
	if MatchExcluded("src/main.go", patterns) {
		t.Fatal("src/main.go was excluded")
	}
}
