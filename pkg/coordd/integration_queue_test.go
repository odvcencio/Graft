package coordd

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/odvcencio/graft/pkg/object"
	"github.com/odvcencio/graft/pkg/repo"
	"github.com/stretchr/testify/require"
)

const testIntegrationRef = "refs/coord/integration/main"

func newIntegrationTestRepo(t *testing.T) (*repo.Repo, *SpeculativeMergeMatrix, object.Hash) {
	t.Helper()
	r, err := repo.Init(t.TempDir())
	require.NoError(t, err)
	base := buildDraftTree(t, r, map[string]string{"shared.txt": "base\n"})
	head := writeIntegrationTestCommit(t, r, base)
	require.NoError(t, r.UpdateRef("refs/heads/main", head))
	m := NewSpeculativeMergeMatrix(r, nil)
	m.SetBaseTree(base)
	return r, m, head
}

func writeIntegrationTestCommit(t *testing.T, r *repo.Repo, tree object.Hash, parents ...object.Hash) object.Hash {
	t.Helper()
	hash, err := r.Store.WriteCommit(&object.CommitObj{TreeHash: tree, Parents: parents, Author: "test", Message: "test draft"})
	require.NoError(t, err)
	return hash
}

func updateIntegrationTestDraft(t *testing.T, m *SpeculativeMergeMatrix, name string, tree object.Hash) {
	t.Helper()
	_, err := m.UpdateAgentDraft(name, tree)
	require.NoError(t, err)
}

func TestIntegrationQueueSelectsMaximalBatchAndPreservesWorktree(t *testing.T) {
	r, matrix, head := newIntegrationTestRepo(t)
	shared := filepath.Join(r.RootDir, "shared.txt")
	require.NoError(t, os.WriteFile(shared, []byte("unstaged\n"), 0o644))
	// Register in reverse order. Alpha wins the conflict over bravo.
	updateIntegrationTestDraft(t, matrix, "charlie", buildDraftTree(t, r, map[string]string{
		"shared.txt": "base\n", "nested/charlie.txt": "added\n",
	}))
	updateIntegrationTestDraft(t, matrix, "bravo", buildDraftTree(t, r, map[string]string{"shared.txt": "bravo\n"}))
	updateIntegrationTestDraft(t, matrix, "alpha", buildDraftTree(t, r, map[string]string{"shared.txt": "alpha\n"}))
	cell, ok := matrix.Snapshot().Cell("alpha", "bravo")
	require.True(t, ok)
	require.Equal(t, CellStatusConflict, cell.Status)

	calls := 0
	q := NewIntegrationQueue(r, matrix, IntegrationQueueOptions{VerifyFunc: func(ctx context.Context, candidate object.Hash, paths []string) error {
		calls++
		require.NoError(t, ctx.Err())
		require.Equal(t, []string{"nested/charlie.txt", "shared.txt"}, paths)
		_, err := r.ResolveRef(testIntegrationRef)
		require.ErrorIs(t, err, os.ErrNotExist)
		commit, err := r.Store.ReadCommit(candidate)
		require.NoError(t, err)
		require.Equal(t, []object.Hash{head}, commit.Parents)
		want := buildDraftTree(t, r, map[string]string{"shared.txt": "alpha\n", "nested/charlie.txt": "added\n"})
		require.Equal(t, want, commit.TreeHash)
		return nil
	}})
	preview, err := q.Run(t.Context(), IntegrationRunOptions{DryRun: true})
	require.NoError(t, err)
	require.Equal(t, "dry_run", preview.Status)
	require.NotEmpty(t, preview.CandidateCommit)
	_, err = os.Stat(q.receiptsPath())
	require.ErrorIs(t, err, os.ErrNotExist)

	receipt, err := q.Run(t.Context(), IntegrationRunOptions{})
	require.NoError(t, err)
	require.Equal(t, 2, calls)
	require.Equal(t, "integrated", receipt.Status)
	require.Equal(t, "passed", receipt.VerificationResult)
	require.Equal(t, []string{"alpha", "charlie"}, receipt.IncludedAgents)
	require.Equal(t, []string{"bravo"}, receipt.SkippedAgents)
	require.Equal(t, receipt.CandidateCommit, receipt.ResultingCommit)

	status, err := NewIntegrationQueue(r, nil, IntegrationQueueOptions{}).Status("refs/heads/main")
	require.NoError(t, err)
	require.Len(t, status.Receipts, 1)
	require.Equal(t, receipt.ResultingCommit, status.Tip)
	require.Equal(t, *receipt, status.Receipts[0])
	currentHead, err := r.ResolveRef("HEAD")
	require.NoError(t, err)
	require.Equal(t, head, currentHead)
	working, err := os.ReadFile(shared)
	require.NoError(t, err)
	require.Equal(t, "unstaged\n", string(working))
	_, err = os.Stat(filepath.Join(r.RootDir, "nested"))
	require.ErrorIs(t, err, os.ErrNotExist)

	retry, err := q.Run(t.Context(), IntegrationRunOptions{})
	require.NoError(t, err)
	require.Equal(t, "no_changes", retry.Status)
	require.Equal(t, receipt.ResultingCommit, retry.ResultingCommit)
	require.Equal(t, 2, calls)
}

func TestIntegrationQueueRecordsFailuresWithoutPublishing(t *testing.T) {
	for _, tc := range []struct {
		name, wantStatus, wantVerification string
	}{
		{"conflict with tip", "conflict", "not_run"},
		{"verification failure", "verification_failed", "failed"},
		{"competing ref update", "ref_changed", "passed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, matrix, head := newIntegrationTestRepo(t)
			tip := head
			if tc.wantStatus == "conflict" {
				other := buildDraftTree(t, r, map[string]string{"shared.txt": "other\n"})
				tip = writeIntegrationTestCommit(t, r, other, head)
			}
			require.NoError(t, r.UpdateRef(testIntegrationRef, tip))
			updateIntegrationTestDraft(t, matrix, "alpha", buildDraftTree(t, r, map[string]string{"shared.txt": "alpha\n"}))
			wantTip := tip
			q := NewIntegrationQueue(r, matrix, IntegrationQueueOptions{VerifyFunc: func(_ context.Context, _ object.Hash, _ []string) error {
				switch tc.wantStatus {
				case "verification_failed":
					return errors.New("targeted check failed")
				case "ref_changed":
					wantTip = writeIntegrationTestCommit(t, r, matrix.BaseTree(), tip)
					return r.UpdateRefCAS(testIntegrationRef, wantTip, tip)
				default:
					t.Fatal("verifier ran on a conflicted tree")
					return nil
				}
			}})
			receipt, err := q.Run(t.Context(), IntegrationRunOptions{})
			require.NoError(t, err)
			require.Equal(t, tc.wantStatus, receipt.Status)
			require.Equal(t, tc.wantVerification, receipt.VerificationResult)
			require.NotEmpty(t, receipt.Error)
			if tc.wantStatus == "conflict" {
				require.Equal(t, "alpha", receipt.ConflictingAgent)
				require.Equal(t, []string{"shared.txt"}, receipt.ConflictPaths)
			} else {
				require.NotEmpty(t, receipt.CandidateCommit)
			}
			require.Equal(t, wantTip, receipt.ResultingCommit)
			status, err := q.Status("")
			require.NoError(t, err)
			require.Equal(t, wantTip, status.Tip)
			require.Equal(t, []IntegrationReceipt{*receipt}, status.Receipts)
		})
	}
}

func TestIntegrationQueuePreservesDraftCommitAncestry(t *testing.T) {
	r, matrix, head := newIntegrationTestRepo(t)
	q := NewIntegrationQueue(r, matrix, IntegrationQueueOptions{})
	first := head
	for _, content := range []string{"first draft\n", "later revision\n"} {
		tree := buildDraftTree(t, r, map[string]string{"shared.txt": content})
		draft := writeIntegrationTestCommit(t, r, tree, first)
		require.NoError(t, r.UpdateRef("refs/coord/drafts/alpha", draft))
		updateIntegrationTestDraft(t, matrix, "alpha", tree)
		receipt, err := q.Run(t.Context(), IntegrationRunOptions{})
		require.NoError(t, err)
		require.Equal(t, "integrated", receipt.Status)
		commit, err := r.Store.ReadCommit(receipt.ResultingCommit)
		require.NoError(t, err)
		require.Equal(t, tree, commit.TreeHash)
		require.Equal(t, draft, commit.Parents[1])
		first = draft
	}
}
