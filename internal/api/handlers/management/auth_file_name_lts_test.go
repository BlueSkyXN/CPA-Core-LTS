package management

import "testing"

func TestUnsafeAuthFileNameDirectoryEntries(t *testing.T) {
	for _, name := range []string{".", "..", " . ", " .. ", "a/b.json", "a\\b.json"} {
		if !isUnsafeAuthFileName(name) {
			t.Errorf("expected unsafe name %q", name)
		}
	}
	if isUnsafeAuthFileName(".account.json") {
		t.Fatal("ordinary hidden files must remain addressable")
	}
}
