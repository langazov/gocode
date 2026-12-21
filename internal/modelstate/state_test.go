package modelstate

import "testing"

// The last-used model follows the user, not the directory it was chosen in.
func TestLastUsedModelIsGlobal(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	projectA, projectB := t.TempDir(), t.TempDir()

	if _, ok := Load(projectA); ok {
		t.Fatal("nothing has been saved yet")
	}
	want := Ref{ProviderID: "openai", ModelID: "gpt-5", Variant: "high"}
	if err := Save(projectA, want); err != nil {
		t.Fatal(err)
	}
	if got, ok := Load(projectB); !ok || got != want {
		t.Fatalf("a directory never used before resumed with %+v (ok=%v), want %+v", got, ok, want)
	}

	// A later switch somewhere else replaces it everywhere, including in a
	// directory that has an older entry of its own.
	newer := Ref{ProviderID: "anthropic", ModelID: "claude-opus-5-5"}
	if err := Save(projectB, newer); err != nil {
		t.Fatal(err)
	}
	if got, _ := Load(projectA); got != newer {
		t.Fatalf("projectA resumed with %+v, want the newest choice %+v", got, newer)
	}
}
