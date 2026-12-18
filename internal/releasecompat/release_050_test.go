package releasecompat

import (
	"strings"
	"testing"
)

// testdata/release-0.5.0.json is scripts/release/compatibility.json at tag
// v0.5.0 with the release identity and self-only policy stamped in, as the
// release build does. The next release nominates v0.5.0 as its tested peer,
// so a contract bump must keep both directions open for the default pool.
func TestNextReleasePairsWithPublishedV050(t *testing.T) {
	old := publishedManifest(t, "0.5.0")
	next, err := Generate("../..", "0.5.1", strings.Repeat("f", 40), old.OS, old.Arch)
	if err != nil {
		t.Fatal(err)
	}
	if err := CheckEvolution(old, next); err != nil {
		t.Fatal(err)
	}
	for _, workers := range []string{"legacy", "split"} {
		for _, test := range []struct {
			from, to Manifest
			op       string
		}{{old, next, "upgrade"}, {next, old, "rollback"}} {
			t.Run(workers+"/"+test.op, func(t *testing.T) {
				pool := testPool(test.from)
				pool.TargetWorkerProfile = workers
				for i := range pool.Participants {
					if pool.Participants[i].Role == "worker" {
						pool.Participants[i].Profile = workers
					}
				}
				v := Preflight(pool, test.to, test.op)
				if !v.Allowed || len(v.Steps) != 6 {
					t.Fatalf("%+v", v)
				}
			})
		}
	}
}
