package store

import "testing"

func TestListOfEveryProjectLeavesOutTheScratchProject(t *testing.T) {
	t.Setenv("TIDED_HOME", t.TempDir())
	addPage(t, "kept", "docs", "https://example.org/docs", "docs")
	addPage(t, ScratchProject, "page-0123456789abcdef", "https://example.org/page", "page")

	if mods, _ := List(""); names(mods) != "kept/docs" {
		t.Fatalf(`List("") = %s, want kept/docs`, names(mods))
	}
	if mods, _ := List(ScratchProject); names(mods) != ScratchProject+"/page-0123456789abcdef" {
		t.Fatalf("List(scratch) = %s", names(mods))
	}
	if err := DeclarableProject(ScratchProject); err == nil {
		t.Fatal("the scratch project can be declared")
	}
	if err := DeclarableProject("kept"); err != nil {
		t.Fatalf("an ordinary project cannot be declared: %v", err)
	}
}
