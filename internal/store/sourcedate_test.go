package store

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestTheSourceDateFollowsTheContent(t *testing.T) {
	t.Setenv("TIDED_HOME", t.TempDir())
	if err := Add(Module{Project: "demo", Name: "fares", Source: "https://example.invalid/fares", Schedule: "1h", Shape: "page"}); err != nil {
		t.Fatal(err)
	}
	may := time.Date(2026, 5, 4, 8, 0, 0, 0, time.UTC)
	june := time.Date(2026, 6, 1, 8, 0, 0, 0, time.UTC)
	put := func(content string, meta PutMeta) {
		t.Helper()
		if _, err := PutFilesWithMeta("demo", "fares", []File{{Path: Path, Content: []byte(content), MIMEType: "text/plain"}}, meta); err != nil {
			t.Fatal(err)
		}
	}
	touch := func(meta PutMeta) {
		t.Helper()
		if err := TouchNotModifiedWithMeta("demo", "fares", meta); err != nil {
			t.Fatal(err)
		}
	}
	want := func(step string, asOf time.Time, basis string) {
		t.Helper()
		if s := GetState("demo", "fares"); !s.SourceAsOf.Equal(asOf) || s.SourceAsOfBasis != basis {
			t.Errorf("%s: %v by %q, want %v by %q", step, s.SourceAsOf, s.SourceAsOfBasis, asOf, basis)
		}
	}

	put("one", PutMeta{SourceAsOf: may, SourceAsOfBasis: "last-modified"})
	want("a dated page", may, "last-modified")
	touch(PutMeta{ETag: `"v1"`})
	want("a 304 that gives no date", may, "last-modified")
	touch(PutMeta{SourceAsOf: june, SourceAsOfBasis: "last-modified"})
	want("a 304 that gives a new one", june, "last-modified")
	put("two", PutMeta{})
	want("new content without a date", time.Time{}, "")
	touch(PutMeta{SourceAsOf: may, SourceAsOfBasis: "last-modified"})
	want("a 304 that gives the first one", may, "last-modified")
	put("two again", PutMeta{})
	touch(PutMeta{SourceAsOf: time.Now().Add(-15 * time.Second), SourceAsOfBasis: "last-modified"})
	want("a 304 that repeats the time of the answer", time.Time{}, "")
	put("three", PutMeta{SourceAsOf: may, SourceAsOfBasis: "item-max"})
	touch(PutMeta{SourceAsOf: june, SourceAsOfBasis: "last-modified"})
	want("a 304 whose header is newer than the newest entry", may, "item-max")
	put("four", PutMeta{SourceAsOf: june})
	want("a date without a basis", time.Time{}, "")
}

// A version keeps the date it was captured with, whatever the source says later.
func TestAVersionKeepsItsSourceDate(t *testing.T) {
	t.Setenv("TIDED_HOME", t.TempDir())
	if err := Add(Module{Project: "demo", Name: "fares", Source: "https://example.invalid/fares", Schedule: "1h", Shape: "page"}); err != nil {
		t.Fatal(err)
	}
	may := time.Date(2026, 5, 4, 8, 0, 0, 0, time.UTC)
	june := may.AddDate(0, 1, 0)
	for _, f := range []struct {
		content string
		meta    PutMeta
	}{
		{"one", PutMeta{SourceAsOf: may, SourceAsOfBasis: "last-modified"}},
		{"one", PutMeta{SourceAsOf: june, SourceAsOfBasis: "last-modified"}}, // the same content, dated anew
		{"two", PutMeta{}},
		{"three", PutMeta{SourceAsOf: june, SourceAsOfBasis: "item-max"}},
	} {
		if _, err := PutFilesWithMeta("demo", "fares", []File{{Path: Path, Content: []byte(f.content), MIMEType: "text/plain"}}, f.meta); err != nil {
			t.Fatal(err)
		}
	}
	vers, err := ListVersions("demo", "fares", 0)
	if err != nil || len(vers) != 3 {
		t.Fatalf("%d versions, error %v", len(vers), err)
	}
	for i, want := range []struct {
		asOf  time.Time
		basis string
	}{{june, "item-max"}, {time.Time{}, ""}, {may, "last-modified"}} {
		if v := vers[i]; !v.SourceAsOf.Equal(want.asOf) || v.SourceAsOfBasis != want.basis {
			t.Errorf("version %d: %v by %q, want %v by %q", v.Version, v.SourceAsOf, v.SourceAsOfBasis, want.asOf, want.basis)
		}
	}
	// An undated version says nothing, rather than the year 1.
	if out, err := json.Marshal(vers[1]); err != nil || strings.Contains(string(out), "source_as_of") {
		t.Errorf("an undated version is written as %s, error %v", out, err)
	}
}
