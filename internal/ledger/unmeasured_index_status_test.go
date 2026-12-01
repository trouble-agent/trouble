package ledger

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/trouble-agent/trouble/internal/types"
)

// TestReadStatusMarksUnbuiltIndexExplicitly proves that the read-only status
// path does not project its record walk as an empty in-memory index. The index
// is not built by ReadStatus, so populated and empty ledgers use the same
// explicit contract: measured=false with a reason.
func TestReadStatusMarksUnbuiltIndexExplicitly(t *testing.T) {
	t.Run("populated", func(t *testing.T) {
		clk := newFakeClock(testNow())
		o := baseTestOptions(t, clk)
		l, err := Open(context.Background(), o)
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		mustAppend(t, l, types.RecordDraft{
			Kind:   types.KIncident,
			Sig:    "psi:sha256v1:unmeasured-index-populated",
			Inc:    types.NewID(types.PInc),
			Origin: types.Origin{HostID: "7f3a91c2d4e5b607", Source: "psi"},
			Actor:  testActor(),
			Payload: map[string]any{
				"state": "detected", "transition": "T01",
			},
		})

		live := l.Status()
		if !live.Index.Measured || live.Index.Incidents == 0 {
			t.Fatalf("live status index = %+v, want a measured populated index", live.Index)
		}
		readOnly, err := ReadStatus(l.Root())
		if err != nil {
			t.Fatalf("ReadStatus: %v", err)
		}
		assertReadOnlyIndexUnmeasured(t, readOnly)
		assertIncidentJSON(t, live, true, 1)
		assertIncidentJSON(t, readOnly, false, 0)
		if readOnly.Records == 0 {
			t.Fatal("read-only status did not observe the populated ledger")
		}
	})

	t.Run("empty", func(t *testing.T) {
		readOnly, err := ReadStatus(testRoot(t))
		if err != nil {
			t.Fatalf("ReadStatus: %v", err)
		}
		assertReadOnlyIndexUnmeasured(t, readOnly)
		assertIncidentJSON(t, readOnly, false, 0)
		assertIncidentJSON(t, types.LedgerStatus{Index: types.IndexStats{Measured: true}}, true, 0)
		if readOnly.Records != 0 {
			t.Fatalf("empty read-only status records = %d, want 0", readOnly.Records)
		}
	})
}

func assertIncidentJSON(t *testing.T, st types.LedgerStatus, present bool, want float64) {
	t.Helper()
	b, err := json.Marshal(st)
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Index map[string]any `json:"index"`
	}
	if err := json.Unmarshal(b, &doc); err != nil {
		t.Fatal(err)
	}
	got, ok := doc.Index["incidents"]
	if ok != present || (ok && got != want) {
		t.Fatalf("index incidents = %v (present=%t), want %v (present=%t); JSON: %s", got, ok, want, present, b)
	}
}

func assertReadOnlyIndexUnmeasured(t *testing.T, st types.LedgerStatus) {
	t.Helper()
	if st.Index.Measured {
		t.Fatalf("read-only index claims measured=true: %+v", st.Index)
	}
	if st.Index.UnmeasuredReason != "read_only_path_did_not_build_index" {
		t.Fatalf("read-only index reason = %q, want read_only_path_did_not_build_index", st.Index.UnmeasuredReason)
	}
	if st.Index.Degraded {
		t.Fatalf("unmeasured index claims degraded=true: %+v", st.Index)
	}
}

// TestReadStatusOmitsUnmeasuredIndexCounts extends the §3.10c contract from
// `incidents` to the whole index block. TRBL-130-R3 made `incidents` absent on
// the read-only path, but `entries`, `groups` and the scan counters still
// marshaled as 0 — so a ledger that holds incidents answered
// entries=0 groups=0 files_scanned=0 lines_scanned=0 measured=false: a fake
// zero the operator reads as "no incidents observed" when the truth is "this
// path never built the index" (the 2026-11-27 dogfood scratch ledger held 20
// incident ids / 66 incident records and status still reported zeros). When
// the index was not built, the block carries only its honesty fields and the
// walk-derived degraded flag; every build-derived member is absent — on a
// populated ledger and an empty one alike. A measured index keeps emitting its
// real values, zeros included.
func TestReadStatusOmitsUnmeasuredIndexCounts(t *testing.T) {
	// The unmeasured members whose absence this contract pins. degraded and
	// degraded_reason stay: the read-only walk derives them from seq holes,
	// so they are a fact of the walk, not of the unbuilt index.
	unmeasuredKeys := []string{
		"entries", "groups", "groups_cold", "incidents", "sources", "days",
		"files_scanned", "bytes_scanned", "lines_scanned", "torn_lines",
		"corrupt_lines", "skipped_newer_schema", "build_ms", "budget_ms",
		"budget_bytes", "index_bytes", "scan_rate_mibs",
		"truncated_before_ts", "cold_evictions_per_min",
	}

	// readIndexDoc reads `ledger status` exactly the way the CLI does — the
	// lock-free ReadStatus walk, serialized as the LedgerStatus document
	// `ledger status --json` prints (indentation is the only difference) —
	// and fails while any unmeasured member still reads as a number.
	readIndexDoc := func(t *testing.T, root string) {
		t.Helper()
		st, err := ReadStatus(root)
		if err != nil {
			t.Fatalf("ReadStatus: %v", err)
		}
		b, err := json.Marshal(st)
		if err != nil {
			t.Fatal(err)
		}
		var doc struct {
			Index map[string]json.RawMessage `json:"index"`
		}
		if err := json.Unmarshal(b, &doc); err != nil {
			t.Fatal(err)
		}
		if measured := string(doc.Index["measured"]); measured != "false" {
			t.Fatalf("read-only index measured = %s, want false (this test pins the unbuilt-index branch): %s", measured, b)
		}
		if doc.Index["unmeasured_reason"] == nil {
			t.Fatalf("unmeasured index omits unmeasured_reason: %s", b)
		}
		for _, k := range unmeasuredKeys {
			if v, ok := doc.Index[k]; ok {
				t.Fatalf("unmeasured index presents %s=%s as a measurement; want the key absent (SPEC-01 §3.10b/§3.10c): %s", k, v, b)
			}
		}
	}

	t.Run("populated", func(t *testing.T) {
		// (a) a real incident record through the real write path.
		clk := newFakeClock(testNow())
		o := baseTestOptions(t, clk)
		l, err := Open(context.Background(), o)
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		mustAppend(t, l, types.RecordDraft{
			Kind:   types.KIncident,
			Sig:    "psi:sha256v1:unmeasured-index-counts",
			Inc:    types.NewID(types.PInc),
			Origin: types.Origin{HostID: "7f3a91c2d4e5b607", Source: "psi"},
			Actor:  testActor(),
			Payload: map[string]any{
				"state": "detected", "transition": "T01",
			},
		})

		// The writer seat measured the same index, so its document keeps the
		// real counts (§3.10c: a measured index reports its actual count,
		// including zero — presence here is the contract, not the value).
		live := l.Status()
		if !live.Index.Measured || live.Index.Incidents != 1 || live.Index.Entries == 0 {
			t.Fatalf("live status index = %+v, want measured with the real counts", live.Index)
		}
		liveB, err := json.Marshal(live)
		if err != nil {
			t.Fatal(err)
		}
		var liveDoc struct {
			Index map[string]json.RawMessage `json:"index"`
		}
		if err := json.Unmarshal(liveB, &liveDoc); err != nil {
			t.Fatal(err)
		}
		for _, k := range []string{"entries", "incidents"} {
			if _, ok := liveDoc.Index[k]; !ok {
				t.Fatalf("measured live index omits %s: %s", k, liveB)
			}
		}

		// (b)+(c): the read-only path must not answer zeros for the members
		// it did not take.
		readIndexDoc(t, l.Root())
	})

	t.Run("empty", func(t *testing.T) {
		readIndexDoc(t, testRoot(t))
	})
}

// ch:trace row=TRBL-130-R2 spec=specs/SPEC-01-ledger.md#3.10b wave=none:serial test=internal/ledger/unmeasured_index_status_test.go::TestReadStatusMarksUnbuiltIndexExplicitly doc=none evidence=internal/ledger/unmeasured_index_status_test.go witness=none:ephemeral-worker-verification verdict=none:foreman-judge commit=none:foreman-integration memory=none:foreman-write
// STATUS: complete
// TIER: T1
// EVIDENCE: internal/ledger/unmeasured_index_status_test.go
