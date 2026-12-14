package planner

import (
	"reflect"
	"strings"
	"testing"

	"github.com/koopycat/cf-redirect/internal/domain"
)

func existing() domain.Redirect {
	return domain.Redirect{ID: "id-1", Source: "https://old.example/path", Target: "https://target.example/old", StatusCode: 308, IncludeSubdomains: true, SubpathMatching: true, PreserveQueryString: true, PreservePathSuffix: true, Comment: "retain me"}
}

func TestEditPreservesOptionsAndComment(t *testing.T) {
	old := existing()
	plan, err := EditRedirect([]domain.Redirect{old}, old.ID, "https://new.example/path", "https://target.example/new")
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Changes) != 1 || plan.Changes[0].Kind != Update {
		t.Fatalf("unexpected plan: %#v", plan)
	}
	got := plan.Changes[0].After
	if got.StatusCode != old.StatusCode || !got.IncludeSubdomains || !got.SubpathMatching || !got.PreserveQueryString || !got.PreservePathSuffix || got.Comment != old.Comment || got.ID != old.ID {
		t.Fatalf("options were not preserved: %#v", got)
	}
	if plan.Changes[0].Before == &old {
		t.Fatal("plan should own copies")
	}
}

func TestAddAndExplicitDelete(t *testing.T) {
	old := existing()
	if _, err := AddRedirect([]domain.Redirect{old}, domain.New(old.Source, "https://other.example")); err == nil {
		t.Fatal("expected duplicate source error")
	}
	add := domain.Redirect{Source: "https://added.example", Target: "https://target.example", StatusCode: 301}
	addPlan, err := AddRedirect([]domain.Redirect{old}, add)
	if err != nil {
		t.Fatal(err)
	}
	if !addPlan.Changes[0].After.PreserveQueryString {
		t.Fatal("every redirect addition must preserve query strings")
	}
	plan, err := DeleteRedirect([]domain.Redirect{old}, old.ID)
	if err != nil || plan.Changes[0].Before.ID != old.ID {
		t.Fatalf("unexpected delete plan: %#v, %v", plan, err)
	}
	if _, err := DeleteRedirect([]domain.Redirect{old}, ""); err == nil {
		t.Fatal("deletion without explicit ID must fail")
	}
}

func TestSetPreserveQueryStringUpdatesEveryDifferentEntry(t *testing.T) {
	alreadyEnabled := existing()
	disabled := domain.Redirect{ID: "id-2", Source: "https://two.example", Target: "https://target.example/two", StatusCode: 302, Comment: "retain me too"}
	plan, err := SetPreserveQueryString([]domain.Redirect{disabled, alreadyEnabled}, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Changes) != 1 || plan.SkippedExisting != 1 {
		t.Fatalf("plan = %#v", plan)
	}
	change := plan.Changes[0]
	if change.Kind != Update || change.Before.ID != disabled.ID || !change.After.PreserveQueryString {
		t.Fatalf("change = %#v", change)
	}
	if change.After.ID != disabled.ID || change.After.StatusCode != disabled.StatusCode || change.After.Comment != disabled.Comment {
		t.Fatalf("bulk edit lost fields: %#v", change.After)
	}
}

func TestSetPreserveQueryStringSortsChangesAndSkipsMatchingEntries(t *testing.T) {
	z := domain.Redirect{ID: "z", Source: "https://z.example", Target: "https://target.example/z", StatusCode: 301}
	a := domain.Redirect{ID: "a", Source: "https://a.example", Target: "https://target.example/a", StatusCode: 301}
	matching := existing()
	plan, err := SetPreserveQueryString([]domain.Redirect{z, matching, a}, true)
	if err != nil {
		t.Fatal(err)
	}
	if plan.SkippedExisting != 1 || len(plan.Changes) != 2 || plan.Changes[0].After.Source != a.Source || plan.Changes[1].After.Source != z.Source {
		t.Fatalf("plan = %#v", plan)
	}
}

func TestSetPreserveQueryStringCanDisableAndHandleEmptyList(t *testing.T) {
	old := existing()
	plan, err := SetPreserveQueryString([]domain.Redirect{old}, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Changes) != 1 || plan.Changes[0].After.PreserveQueryString {
		t.Fatalf("plan = %#v", plan)
	}
	plan, err = SetPreserveQueryString(nil, true)
	if err != nil || !plan.Empty() {
		t.Fatalf("empty plan = %#v, %v", plan, err)
	}
}

func TestDeleteAllUsesEveryExplicitID(t *testing.T) {
	one := existing()
	two := domain.Redirect{ID: "id-2", Source: "https://two.example", Target: "https://target.example/two", StatusCode: 301}
	plan, err := DeleteAll([]domain.Redirect{two, one})
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Changes) != 2 {
		t.Fatalf("changes = %d", len(plan.Changes))
	}
	for i, wantID := range []string{two.ID, one.ID} {
		change := plan.Changes[i]
		if change.Kind != Delete || change.Before == nil || change.Before.ID != wantID || change.After != nil {
			t.Fatalf("change %d = %#v", i, change)
		}
	}
	plan, err = DeleteAll(nil)
	if err != nil || !plan.Empty() {
		t.Fatalf("empty DeleteAll = %#v, %v", plan, err)
	}
}

func TestDeleteAllRejectsCurrentItemsWithoutIDs(t *testing.T) {
	_, err := DeleteAll([]domain.Redirect{{Source: "https://one.example", Target: "https://target.example", StatusCode: 301}})
	if err == nil {
		t.Fatal("expected missing ID error")
	}
}

func TestImportUpsertPreservesExistingAndNeverDeletesOmitted(t *testing.T) {
	old := existing()
	omitted := domain.Redirect{ID: "id-2", Source: "https://omitted.example", Target: "https://keep.example", StatusCode: 302, Comment: "untouched"}
	unchanged := domain.Redirect{ID: "id-3", Source: "https://unchanged.example", Target: "https://target.example/unchanged", StatusCode: 302, PreserveQueryString: true, Comment: "retain unchanged"}
	imported := []domain.Redirect{
		domain.New(old.Source, "https://target.example/changed"),
		domain.New("https://added.example", "https://target.example/added"),
		domain.New(unchanged.Source, unchanged.Target),
	}
	plan, err := ImportUpsert([]domain.Redirect{old, omitted, unchanged}, imported)
	if err != nil {
		t.Fatal(err)
	}
	adds, updates, deletes := plan.Counts()
	if adds != 1 || updates != 1 || deletes != 0 || plan.SkippedExisting != 1 {
		t.Fatalf("counts = %d,%d,%d, skipped=%d", adds, updates, deletes, plan.SkippedExisting)
	}
	for _, change := range plan.Changes {
		if change.Kind == Add && !change.After.PreserveQueryString {
			t.Fatalf("imported addition must preserve query strings: %#v", change.After)
		}
		if change.Kind == Update {
			if change.After.Comment != old.Comment || change.After.StatusCode != old.StatusCode || !change.After.PreservePathSuffix {
				t.Fatalf("upsert lost options: %#v", change.After)
			}
		}
		if change.Before != nil && change.Before.ID == omitted.ID {
			t.Fatal("omitted item was included in plan")
		}
	}
}

func TestImportAllExistingRowsReportsSkippedWithoutMutations(t *testing.T) {
	old := existing()
	plan, err := ImportUpsert([]domain.Redirect{old}, []domain.Redirect{domain.New(old.Source, old.Target)})
	if err != nil {
		t.Fatal(err)
	}
	if !plan.Empty() || plan.SkippedExisting != 1 {
		t.Fatalf("plan = %#v", plan)
	}
}

func TestImportUpsertExactMatchingPreservesFieldsAndOwnsCopies(t *testing.T) {
	old := domain.Redirect{ID: "old", Source: "https://source.example/Path", Target: "https://target.example/old", StatusCode: 307, Comment: "keep all false options"}
	omitted := old
	omitted.ID, omitted.Source = "case-sensitive", "https://source.example/path"
	unchanged := existing()
	current := []domain.Redirect{old, omitted, unchanged}
	candidate := domain.Redirect{ID: "ignore-import-id", Source: old.Source, Target: "https://target.example/new", StatusCode: 302,
		IncludeSubdomains: true, SubpathMatching: true, PreserveQueryString: true, PreservePathSuffix: true, Comment: "ignore-import-comment"}
	added := domain.Redirect{ID: "clear-import-id", Source: "source.example/Path", Target: "https://target.example/added", StatusCode: 308, Comment: "new comment"}
	imported := []domain.Redirect{added, domain.New(unchanged.Source, unchanged.Target), candidate}
	originalCurrent := append([]domain.Redirect(nil), current...)
	originalImported := append([]domain.Redirect(nil), imported...)

	plan, err := ImportUpsert(current, imported)
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Changes) != 2 || plan.SkippedExisting != 1 {
		t.Fatalf("plan = %#v", plan)
	}
	wantUpdated := old
	wantUpdated.Target = candidate.Target
	update := plan.Changes[0]
	if update.Kind != Update || update.Before == nil || *update.Before != old || update.After == nil || *update.After != wantUpdated {
		t.Fatalf("existing fields were changed beyond target: %#v", update)
	}
	wantAdded := added
	wantAdded.ID, wantAdded.PreserveQueryString = "", true
	add := plan.Changes[1]
	if add.Kind != Add || add.Before != nil || add.After == nil || *add.After != wantAdded {
		t.Fatalf("schemeless source must add, not replace another exact source: %#v", add)
	}
	if !reflect.DeepEqual(current, originalCurrent) || !reflect.DeepEqual(imported, originalImported) {
		t.Fatal("import planning mutated an input snapshot")
	}

	reordered, err := ImportUpsert(current, []domain.Redirect{candidate, imported[1], added})
	if err != nil || !reflect.DeepEqual(plan, reordered) {
		t.Fatalf("import ordering changed deterministic plan: %#v, %v", reordered, err)
	}
	current[0].Target = "https://mutated.example"
	imported[0].Comment = "mutated"
	if *update.Before != old || *update.After != wantUpdated || *add.After != wantAdded {
		t.Fatal("plan retained pointers into the caller's mutable input slices")
	}
}

func TestImportUpsertRetainsValidationAndReturnsNoPartialPlan(t *testing.T) {
	old := existing()
	duplicateSource := old
	duplicateSource.ID = "other-id"
	duplicateID := old
	duplicateID.Source = "https://other.example"
	missingID := old
	missingID.ID = ""
	invalidCurrent := old
	invalidCurrent.Target = "not-a-target-url"
	validCandidate := domain.New("https://added.example", "https://target.example")
	invalidCandidate := domain.New("https://invalid.example", "not-a-target-url")
	for _, tc := range []struct {
		name     string
		current  []domain.Redirect
		imported []domain.Redirect
		wantErr  string
	}{
		{name: "duplicate current source", current: []domain.Redirect{old, duplicateSource}, wantErr: "duplicate current source"},
		{name: "duplicate current ID", current: []domain.Redirect{old, duplicateID}, wantErr: "duplicate current item ID"},
		{name: "missing current ID", current: []domain.Redirect{missingID}, wantErr: "has no item ID"},
		{name: "invalid current before imported", current: []domain.Redirect{invalidCurrent}, imported: []domain.Redirect{invalidCandidate}, wantErr: "current redirect"},
		{name: "invalid imported row", current: []domain.Redirect{old}, imported: []domain.Redirect{validCandidate, invalidCandidate}, wantErr: "import source"},
		{name: "duplicate imported row", imported: []domain.Redirect{validCandidate, validCandidate}, wantErr: "duplicate imported source"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plan, err := ImportUpsert(tc.current, tc.imported)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) || !plan.Empty() || plan.SkippedExisting != 0 {
				t.Fatalf("plan/error = %#v, %v; want %q", plan, err, tc.wantErr)
			}
		})
	}
}

func TestImportRejectsDuplicateSource(t *testing.T) {
	item := domain.New("https://same.example", "https://one.example")
	other := domain.New(item.Source, "https://two.example")
	if _, err := ImportUpsert(nil, []domain.Redirect{item, other}); err == nil {
		t.Fatal("expected duplicate import error")
	}
}
