package planner

import (
	"fmt"
	"testing"

	"github.com/koopycat/cf-redirect/internal/domain"
)

// BenchmarkImportUpsert measures the common large import where every source
// already exists and only targets change. Setup is outside the measured loop.
func BenchmarkImportUpsert(b *testing.B) {
	for _, size := range []int{1_000, 10_000} {
		b.Run(fmt.Sprintf("existing_changed/%d", size), func(b *testing.B) {
			current := make([]domain.Redirect, size)
			imported := make([]domain.Redirect, size)
			for i := range current {
				current[i] = domain.Redirect{
					ID: fmt.Sprintf("id-%05d", i), Source: fmt.Sprintf("https://source.example/%05d", i),
					Target: fmt.Sprintf("https://target.example/old/%05d", i), StatusCode: 308,
					IncludeSubdomains: true, SubpathMatching: true, PreserveQueryString: true,
					PreservePathSuffix: true, Comment: "retain this comment",
				}
				imported[i] = domain.New(current[i].Source, fmt.Sprintf("https://target.example/new/%05d", i))
			}
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				plan, err := ImportUpsert(current, imported)
				if err != nil {
					b.Fatal(err)
				}
				if len(plan.Changes) != size || plan.SkippedExisting != 0 {
					b.Fatalf("unexpected plan: %d changes, %d skipped", len(plan.Changes), plan.SkippedExisting)
				}
			}
		})
	}
}
