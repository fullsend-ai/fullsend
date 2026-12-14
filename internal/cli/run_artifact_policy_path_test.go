package cli

import (
	"os"
	"path/filepath"
	"testing"
)

func TestRunArtifactPolicyPathBoundary(t *testing.T) {
	root := t.TempDir()
	t.Setenv("RUNNER_TEMP", root)
	for _, name := range []string{"relative", "outside root", "directly in root", "directory symlink", "file symlink", "public directory", "public file", "not regular", "wrong filename", "parent traversal", "missing directory", "unallocated directory"} {
		t.Run(name, func(t *testing.T) {
			dir, err := os.MkdirTemp(root, "fullsend-artifact-policy.")
			if err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(dir, "policy.json")
			if err := os.WriteFile(path, []byte(`{"version":1,"content":"all"}`), 0600); err != nil {
				t.Fatal(err)
			}
			switch name {
			case "relative":
				path = "../policy.json"
			case "outside root":
				path = filepath.Join(t.TempDir(), "policy.json")
			case "directly in root":
				path = filepath.Join(root, "policy.json")
			case "directory symlink":
				link := dir + "-link"
				if err := os.Symlink(dir, link); err != nil {
					t.Fatal(err)
				}
				path = filepath.Join(link, "policy.json")
			case "file symlink":
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(filepath.Join(t.TempDir(), "target"), path); err != nil {
					t.Fatal(err)
				}
			case "public directory":
				if err := os.Chmod(dir, 0755); err != nil {
					t.Fatal(err)
				}
			case "public file":
				if err := os.Chmod(path, 0644); err != nil {
					t.Fatal(err)
				}
			case "not regular":
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
				if err := os.Mkdir(path, 0600); err != nil {
					t.Fatal(err)
				}
			case "wrong filename":
				path = filepath.Join(dir, "other.json")
			case "missing directory":
				path = filepath.Join(root, "fullsend-artifact-policy.missing", "policy.json")
			case "unallocated directory":
				other := filepath.Join(root, "ordinary-directory")
				if err := os.Mkdir(other, 0700); err != nil {
					t.Fatal(err)
				}
				path = filepath.Join(other, "policy.json")
			case "parent traversal":
				path = dir + "/../" + filepath.Base(dir) + "/policy.json"
			}
			if _, err := loadRunArtifactPolicy(path); err == nil {
				t.Fatal("accepted an unsafe read path")
			}
			if err := publishRunArtifactPolicy(path, []byte("replacement")); err == nil {
				t.Fatal("accepted an unsafe write path")
			}
		})
	}
}

func TestRunArtifactPolicyAtomicReplacement(t *testing.T) {
	path := newRunPolicyPath(t)
	if err := publishRunArtifactPolicy(path, []byte("first")); err != nil {
		t.Fatal(err)
	}
	old, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer old.Close()
	before, err := old.Stat()
	if err != nil {
		t.Fatal(err)
	}
	if err := publishRunArtifactPolicy(path, []byte("second")); err != nil {
		t.Fatal(err)
	}
	after, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if os.SameFile(before, after) {
		t.Fatal("policy was overwritten in place")
	}
	got, err := loadRunArtifactPolicy(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "second" {
		t.Fatalf("got %q", got)
	}
}
