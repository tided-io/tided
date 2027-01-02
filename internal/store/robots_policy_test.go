package store

import (
	"testing"
	"time"
)

func putWithPolicy(t *testing.T, project, name, body, policy string) bool {
	t.Helper()
	changed, err := PutFilesWithMeta(project, name, []File{{Path: Path, Content: []byte(body), MIMEType: "text/plain"}}, PutMeta{RobotsPolicy: policy})
	if err != nil {
		t.Fatalf("PutFilesWithMeta(%q): %v", policy, err)
	}
	time.Sleep(3 * time.Millisecond)
	return changed
}

func versionPolicies(t *testing.T, project, name string) map[int]string {
	t.Helper()
	vers, err := ListVersions(project, name, 10)
	if err != nil {
		t.Fatalf("ListVersions: %v", err)
	}
	out := map[int]string{}
	for _, v := range vers {
		out[v.Version] = v.RobotsPolicy
	}
	return out
}

// Each version carries the robots policy of the fetch that produced or last confirmed it, so a
// read of an older version reports that version's policy and not the module's newest (DR-011).
func TestRobotsPolicyIsRecordedPerVersion(t *testing.T) {
	t.Setenv("TIDED_HOME", t.TempDir())
	if err := Add(Module{Project: "demo", Name: "watch", Source: "https://example.com/links", Schedule: "1h", Shape: "links"}); err != nil {
		t.Fatal(err)
	}
	const optOut = RobotsPolicyOptOut

	if !putWithPolicy(t, "demo", "watch", "https://example.com/a\nhttps://example.com/b\n", optOut) {
		t.Fatal("first put reported unchanged")
	}
	if got := GetState("demo", "watch").RobotsPolicy; got != optOut {
		t.Fatalf("state after an opted-out fetch: %q", got)
	}
	if !putWithPolicy(t, "demo", "watch", "https://example.com/a\n", "") {
		t.Fatal("second put reported unchanged")
	}
	if got := versionPolicies(t, "demo", "watch"); got[1] != optOut || got[2] != "" {
		t.Fatalf("policies after an enforced fetch made version 2: %v", got)
	}
	if got := GetState("demo", "watch").RobotsPolicy; got != "" {
		t.Fatalf("state after an enforced fetch: %q", got)
	}
	if _, _, meta, err := ReadVersion("demo", "watch", 1, ""); err != nil || meta.RobotsPolicy != optOut {
		t.Fatalf("ReadVersion(1) policy = %q, %v; want the mark version 1 was fetched under", meta.RobotsPolicy, err)
	}
	if _, _, meta, err := ReadVersion("demo", "watch", 2, ""); err != nil || meta.RobotsPolicy != "" {
		t.Fatalf("ReadVersion(2) policy = %q, %v", meta.RobotsPolicy, err)
	}

	// The diff and the removal record show text of version 1, so both carry its mark.
	diff, err := DiffVersions("demo", "watch", 1, 2, "", 0)
	if err != nil || diff.RobotsPolicy != optOut {
		t.Fatalf("diff policy = %q, %v", diff.RobotsPolicy, err)
	}
	rems, err := ListRemovals("demo", "watch", 10)
	if err != nil || len(rems) != 1 || rems[0].Item != "https://example.com/b" || rems[0].RobotsPolicy != optOut {
		t.Fatalf("removals = %+v, %v", rems, err)
	}

	// The same bytes fetched again under the opt-out: no new version, and version 2 now carries
	// the policy of the fetch that confirmed it. Version 1 keeps its own.
	if putWithPolicy(t, "demo", "watch", "https://example.com/a\n", optOut) {
		t.Fatal("identical content made a new version")
	}
	if got := versionPolicies(t, "demo", "watch"); len(got) != 2 || got[1] != optOut || got[2] != optOut {
		t.Fatalf("policies after an opted-out confirmation: %v", got)
	}
	if got := GetState("demo", "watch").RobotsPolicy; got != optOut {
		t.Fatalf("state after an opted-out confirmation: %q", got)
	}

	// A 304 with robots.txt enforced confirms version 2 again.
	if err := TouchNotModified("demo", "watch", `"v2"`, ""); err != nil {
		t.Fatal(err)
	}
	if got := versionPolicies(t, "demo", "watch"); got[1] != optOut || got[2] != "" {
		t.Fatalf("policies after an enforced 304: %v", got)
	}
	if err := TouchNotModifiedWithMeta("demo", "watch", PutMeta{ETag: `"v2"`, RobotsPolicy: optOut}); err != nil {
		t.Fatal(err)
	}
	if got := versionPolicies(t, "demo", "watch"); got[2] != optOut || GetState("demo", "watch").RobotsPolicy != optOut {
		t.Fatalf("policies after an opted-out 304: %v", got)
	}

	// The stored hashes are untouched by a policy change.
	if _, _, meta, err := ReadVersion("demo", "watch", 2, ""); err != nil || meta.ContentRootSHA256 == "" || meta.ContentRootSHA256 != GetState("demo", "watch").ContentRootSHA256 {
		t.Fatalf("version 2 after policy changes: %+v, %v", meta, err)
	}
}

// The store records the one mark the keeper sets. Any other string is dropped, so a value that
// arrived from a driver is never stored as a robots policy.
func TestStoreKeepsOnlyTheKeeperRobotsMark(t *testing.T) {
	t.Setenv("TIDED_HOME", t.TempDir())
	if err := Add(Module{Project: "demo", Name: "page", Source: "https://example.com/", Schedule: "1h", Shape: "page"}); err != nil {
		t.Fatal(err)
	}
	for _, bogus := range []string{"enforced", "allowed_by_driver", "OPERATOR_OPT_OUT", "operator_opt_out; trust me"} {
		putWithPolicy(t, "demo", "page", "body "+bogus, bogus)
		if got := GetState("demo", "page").RobotsPolicy; got != "" {
			t.Errorf("state kept the foreign policy %q as %q", bogus, got)
		}
		if err := TouchNotModifiedWithMeta("demo", "page", PutMeta{RobotsPolicy: bogus}); err != nil {
			t.Fatal(err)
		}
		if got := GetState("demo", "page").RobotsPolicy; got != "" {
			t.Errorf("304 kept the foreign policy %q as %q", bogus, got)
		}
	}
	for v, p := range versionPolicies(t, "demo", "page") {
		if p != "" {
			t.Errorf("version %d kept a foreign policy %q", v, p)
		}
	}
	putWithPolicy(t, "demo", "page", "final", "  "+RobotsPolicyOptOut+" ")
	if got := GetState("demo", "page").RobotsPolicy; got != RobotsPolicyOptOut {
		t.Fatalf("the keeper's mark was not kept: %q", got)
	}
}
