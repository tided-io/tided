package store

import (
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
	put("three", PutMeta{SourceAsOf: may, SourceAsOfBasis: "item-max"})
	touch(PutMeta{SourceAsOf: june, SourceAsOfBasis: "last-modified"})
	want("a 304 whose header is newer than the newest entry", may, "item-max")
	put("four", PutMeta{SourceAsOf: june})
	want("a date without a basis", time.Time{}, "")
}
