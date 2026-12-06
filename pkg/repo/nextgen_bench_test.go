package repo

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/odvcencio/graft/pkg/object"
	"github.com/odvcencio/graft/pkg/tqindex"
)

func BenchmarkFormatV2AddCommit(b *testing.B) {
	dir := b.TempDir()
	r, err := Init(dir)
	if err != nil {
		b.Fatalf("Init: %v", err)
	}
	if !r.IsChunkStoreEnabled() || !r.IsBinaryIndexEnabled() {
		b.Fatalf("expected Format v2 chunk_store + binary_index enabled")
	}

	const numFiles = 10
	paths := make([]string, 0, numFiles)
	for i := 0; i < numFiles; i++ {
		name := fmt.Sprintf("svc_%02d.go", i)
		src := fmt.Sprintf(`package benchpkg

func HandleRequest%02d(id string, amount int) (int, error) {
	if id == "" {
		return 0, nil
	}
	return amount + %d, nil
}

func ValidatePayload%02d(raw []byte) bool {
	return len(raw) > %d
}
`, i, i+1, i, i)
		if err := os.WriteFile(filepath.Join(dir, name), []byte(src), 0o644); err != nil {
			b.Fatalf("write %s: %v", name, err)
		}
		paths = append(paths, name)
	}
	if err := r.Add(paths); err != nil {
		b.Fatalf("initial Add: %v", err)
	}
	if _, err := r.Commit("initial v2 tree", "Bench <bench@example.com>"); err != nil {
		b.Fatalf("initial Commit: %v", err)
	}

	targetPath := filepath.Join(dir, "svc_00.go")
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		updated := fmt.Sprintf(`package benchpkg

func HandleRequest00(id string, amount int) (int, error) {
	if id == "" {
		return 0, nil
	}
	return amount + %d, nil
}

func ValidatePayload00(raw []byte) bool {
	return len(raw) > 0
}
`, i+10)
		if err := os.WriteFile(targetPath, []byte(updated), 0o644); err != nil {
			b.Fatalf("write iter %d: %v", i, err)
		}
		if err := r.Add([]string{"svc_00.go"}); err != nil {
			b.Fatalf("Add iter %d: %v", i, err)
		}
		if _, err := r.Commit(fmt.Sprintf("iter %d", i), "Bench <bench@example.com>"); err != nil {
			b.Fatalf("Commit iter %d: %v", i, err)
		}
	}
}

func BenchmarkMergeTreesCrossFileMove(b *testing.B) {
	dir := b.TempDir()
	r, err := Init(dir)
	if err != nil {
		b.Fatalf("Init: %v", err)
	}

	writeCommit := func(files map[string]string, msg string) (object.Hash, object.Hash) {
		for name, content := range files {
			if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
				b.Fatalf("write %s: %v", name, err)
			}
		}
		names := make([]string, 0, len(files))
		for name := range files {
			names = append(names, name)
		}
		if err := r.Add(names); err != nil {
			b.Fatalf("Add(%s): %v", msg, err)
		}
		ch, err := r.Commit(msg, "Bench <bench@example.com>")
		if err != nil {
			b.Fatalf("Commit(%s): %v", msg, err)
		}
		c, err := r.Store.ReadCommit(ch)
		if err != nil {
			b.Fatalf("ReadCommit(%s): %v", msg, err)
		}
		return ch, c.TreeHash
	}

	baseBilling := `package billing

func ComputeInvoiceTotal(subtotal int, taxBps int) int {
	tax := (subtotal * taxBps) / 10000
	return subtotal + tax
}

func FormatReceipt(customer string, total int) string {
	return customer + ":" + string(rune(total))
}
`
	basePricing := `package billing

func ApplyDiscount(total int, pct int) int {
	return total - (total*pct)/100
}
`
	baseCommit, baseTree := writeCommit(map[string]string{
		"billing.go": baseBilling,
		"pricing.go": basePricing,
	}, "base")

	// Branch A (ours): moves ComputeInvoiceTotal from billing.go -> pricing.go.
	if err := r.CreateBranch("ours", baseCommit); err != nil {
		b.Fatalf("CreateBranch ours: %v", err)
	}
	if err := r.CreateBranch("theirs", baseCommit); err != nil {
		b.Fatalf("CreateBranch theirs: %v", err)
	}

	if err := r.Checkout("ours"); err != nil {
		b.Fatalf("Checkout ours: %v", err)
	}
	oursBilling := `package billing

func FormatReceipt(customer string, total int) string {
	return customer + ":" + string(rune(total))
}
`
	oursPricing := `package billing

func ApplyDiscount(total int, pct int) int {
	return total - (total*pct)/100
}

func ComputeInvoiceTotal(subtotal int, taxBps int) int {
	tax := (subtotal * taxBps) / 10000
	return subtotal + tax
}
`
	_, oursTree := writeCommit(map[string]string{
		"billing.go": oursBilling,
		"pricing.go": oursPricing,
	}, "ours move")

	// Branch B (theirs): concurrently edits ComputeInvoiceTotal in billing.go.
	if err := r.Checkout("theirs"); err != nil {
		b.Fatalf("Checkout theirs: %v", err)
	}
	theirsBilling := `package billing

func ComputeInvoiceTotal(subtotal int, taxBps int) int {
	if subtotal <= 0 {
		return 0
	}
	tax := (subtotal * taxBps) / 10000
	return subtotal + tax
}

func FormatReceipt(customer string, total int) string {
	return customer + ":" + string(rune(total))
}
`
	_, theirsTree := writeCommit(map[string]string{
		"billing.go": theirsBilling,
		"pricing.go": basePricing,
	}, "theirs edit")

	// Sanity check once before timing.
	check, err := r.MergeTrees(baseTree, oursTree, theirsTree)
	if err != nil {
		b.Fatalf("MergeTrees preflight: %v", err)
	}
	if check.HasConflicts || len(check.CrossFileMoves) != 1 {
		b.Fatalf("MergeTrees preflight conflicts=%v moves=%d, want false and 1", check.HasConflicts, len(check.CrossFileMoves))
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		res, err := r.MergeTrees(baseTree, oursTree, theirsTree)
		if err != nil {
			b.Fatalf("MergeTrees: %v", err)
		}
		if res.HasConflicts || len(res.CrossFileMoves) != 1 {
			b.Fatalf("unexpected merge result: conflicts=%v moves=%d", res.HasConflicts, len(res.CrossFileMoves))
		}
	}
}

func BenchmarkSliceReadAndPatch(b *testing.B) {
	dir := b.TempDir()
	r, err := Init(dir)
	if err != nil {
		b.Fatalf("Init: %v", err)
	}

	authSrc := `package app

func ParseClaims(token string) string {
	return token
}

func VerifyToken(token string) bool {
	claims := ParseClaims(token)
	return len(claims) > 8
}
`
	handlerSrc := `package app

func HandleLogin(token string) bool {
	return VerifyToken(token)
}
`
	if err := os.WriteFile(filepath.Join(dir, "auth.go"), []byte(authSrc), 0o644); err != nil {
		b.Fatalf("write auth.go: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "handler.go"), []byte(handlerSrc), 0o644); err != nil {
		b.Fatalf("write handler.go: %v", err)
	}
	if err := r.Add([]string{"auth.go", "handler.go"}); err != nil {
		b.Fatalf("Add: %v", err)
	}
	ch, err := r.Commit("slice base", "Bench <bench@example.com>")
	if err != nil {
		b.Fatalf("Commit: %v", err)
	}
	c, err := r.Store.ReadCommit(ch)
	if err != nil {
		b.Fatalf("ReadCommit: %v", err)
	}
	baseTree := c.TreeHash
	ctx := context.Background()

	// Preflight ReadSlice to verify selector and target extraction.
	preSlice, err := r.ReadSlice(ctx, baseTree, []string{"auth.go::VerifyToken"}, SliceOptions{BudgetTokens: 2000})
	if err != nil || len(preSlice.Targets) == 0 {
		b.Fatalf("ReadSlice preflight: err=%v targets=%d", err, len(preSlice.Targets))
	}

	newBody := `func VerifyToken(token string) bool {
	claims := ParseClaims(token)
	return len(claims) > 12
}`

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		sl, err := r.ReadSlice(ctx, baseTree, []string{"auth.go::VerifyToken"}, SliceOptions{BudgetTokens: 2000})
		if err != nil {
			b.Fatalf("ReadSlice: %v", err)
		}
		target := sl.Targets[0]
		res, err := r.ApplyChunkPatchset(baseTree, []ChunkPatch{
			{
				Path:             target.Path,
				IdentityKey:      target.IdentityKey,
				ExpectedBodyHash: target.BodyHash,
				Action:           ChunkPatchReplace,
				NewBody:          newBody,
			},
		})
		if err != nil {
			b.Fatalf("ApplyChunkPatchset: %v", err)
		}
		if res.NewTreeHash == "" || res.NewTreeHash == baseTree {
			b.Fatalf("unexpected patched tree hash: %q", res.NewTreeHash)
		}
	}
}

func BenchmarkGTQVSemanticSearchWithSidecars(b *testing.B) {
	dir := b.TempDir()
	r, err := Init(dir)
	if err != nil {
		b.Fatalf("Init: %v", err)
	}

	// Populate 20 files (~40 declarations) across distinct domains and pack them into a .gtqv sidecar.
	domains := []string{"jwt", "postgres", "redis", "kafka", "stripe", "oauth", "grpc", "metrics", "search", "cache"}
	var batch1 []string
	for i := 0; i < 20; i++ {
		dom := domains[i%len(domains)]
		name := fmt.Sprintf("mod_%02d_%s.go", i, dom)
		src := fmt.Sprintf(`package benchapp

func Execute%sHandler%02d(endpoint string, timeout int) error {
	return dispatch%sPipeline%02d(endpoint, timeout)
}

func Build%sClient%02d(addr string) string {
	return addr + "/%s/%02d"
}
`, dom, i, dom, i, dom, i, dom, i)
		if err := os.WriteFile(filepath.Join(dir, name), []byte(src), 0o644); err != nil {
			b.Fatalf("write %s: %v", name, err)
		}
		batch1 = append(batch1, name)
	}
	if err := r.Add(batch1); err != nil {
		b.Fatalf("Add batch1: %v", err)
	}
	if _, err := r.Commit("seed sidecar corpus", "Bench <bench@example.com>"); err != nil {
		b.Fatalf("Commit batch1: %v", err)
	}
	if _, err := r.GC(); err != nil {
		b.Fatalf("GC: %v", err)
	}

	// Remove primary vectors.gtqv and add 2 fresh files so primary vectors.gtqv
	// holds only new chunks while the 40 historical chunks live in pack .gtqv sidecars.
	if err := os.Remove(r.VectorsIndexPath()); err != nil {
		b.Fatalf("remove primary vectors.gtqv: %v", err)
	}
	freshSrc := `package benchapp

func VerifyFreshSessionCookie(cookie string) bool {
	return len(cookie) > 16
}
`
	if err := os.WriteFile(filepath.Join(dir, "session_fresh.go"), []byte(freshSrc), 0o644); err != nil {
		b.Fatalf("write session_fresh.go: %v", err)
	}
	if err := r.Add([]string{"session_fresh.go"}); err != nil {
		b.Fatalf("Add fresh: %v", err)
	}
	if _, err := r.Commit("fresh primary chunk", "Bench <bench@example.com>"); err != nil {
		b.Fatalf("Commit fresh: %v", err)
	}

	idx, err := r.OpenVectorIndex()
	if err != nil {
		b.Fatalf("OpenVectorIndex: %v", err)
	}
	if idx.PrimaryLen() == 0 || idx.SidecarLen() == 0 {
		b.Fatalf("expected both primary (%d) and sidecar (%d) vectors", idx.PrimaryLen(), idx.SidecarLen())
	}

	ctx := context.Background()
	emb := tqindex.NewStructuralEmbedder()
	query := "postgres database pipeline client endpoint"

	// Warm corpora and verify a sidecar chunk is returned.
	preHits, err := idx.Search(ctx, query, emb, tqindex.SearchOptions{TopK: 5})
	if err != nil || len(preHits) == 0 {
		b.Fatalf("warm Search failed: err=%v hits=%d", err, len(preHits))
	}

	b.Run("Matryoshka", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			hits, err := idx.Search(ctx, query, emb, tqindex.SearchOptions{
				TopK:        5,
				UseFastScan: false,
			})
			if err != nil || len(hits) == 0 {
				b.Fatalf("Matryoshka Search: err=%v hits=%d", err, len(hits))
			}
		}
	})

	b.Run("FastScan", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			hits, err := idx.Search(ctx, query, emb, tqindex.SearchOptions{
				TopK:        5,
				UseFastScan: true,
			})
			if err != nil || len(hits) == 0 {
				b.Fatalf("FastScan Search: err=%v hits=%d", err, len(hits))
			}
		}
	})
}
