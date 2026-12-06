package tqindex

import (
	"context"
	"fmt"
	"reflect"
	"testing"

	"github.com/odvcencio/graft/pkg/object"
)

type hybridTestEmbedder struct {
	*StructuralEmbedder
}

func (e hybridTestEmbedder) EmbedChunk(_ context.Context, in ChunkInput) ([]float32, error) {
	vec := make([]float32, e.Dim())
	if in.Name == "VerifyJWTToken" {
		vec[1] = 1
	} else {
		vec[0] = 1
	}
	return vec, nil
}

func (e hybridTestEmbedder) EmbedQuery(context.Context, string) ([]float32, error) {
	vec := make([]float32, e.Dim())
	vec[0] = 1
	return vec, nil
}

func TestHybridSearchExactIdentifier(t *testing.T) {
	ctx := context.Background()
	idx := NewIndex("", nil)
	emb := hybridTestEmbedder{NewStructuralEmbedder()}
	exactHash := object.HashObject(object.TypeEntity, []byte("exact"))
	decoyHash := object.HashObject(object.TypeEntity, []byte("decoy"))
	for _, in := range []ChunkInput{
		{ChunkHash: exactHash, Name: "VerifyJWTToken", Path: "auth/jwt.go",
			IdentityKey: "decl:method_declaration:*Claims:VerifyJWTToken:0", DeclKind: "method_declaration",
			Signature: "func (c *Claims) VerifyJWTToken(token string) bool"},
		{ChunkHash: decoyHash, Name: "TokenVerifier", Path: "other/token.go",
			IdentityKey: "decl:function_declaration::TokenVerifier:0", DeclKind: "function_declaration",
			Signature: "func TokenVerifier(jwt string) bool"},
	} {
		if _, _, err := idx.UpsertChunk(ctx, in, emb); err != nil {
			t.Fatal(err)
		}
	}

	for _, fast := range []bool{false, true} {
		t.Run(fmt.Sprintf("fastscan=%v", fast), func(t *testing.T) {
			opts := HybridSearchOptions{SearchOptions: SearchOptions{TopK: 1, UseFastScan: fast}}
			baseline, err := idx.Search(ctx, "Claims.VerifyJWTToken", emb, opts.SearchOptions)
			if err != nil || len(baseline) != 1 || baseline[0].ChunkHash != decoyHash {
				t.Fatalf("semantic baseline = %+v, %v; want decoy", baseline, err)
			}
			hits, err := idx.HybridSearch(ctx, "Claims.VerifyJWTToken", emb, opts)
			if err != nil || len(hits) != 1 || hits[0].ChunkHash != exactHash {
				t.Fatalf("hybrid hits = %+v, %v; want exact identifier", hits, err)
			}
			opts.SemanticWeight = 1
			hits, err = idx.HybridSearch(ctx, "Claims.VerifyJWTToken", emb, opts)
			if err != nil || len(hits) != 1 || hits[0].ChunkHash != decoyHash || hits[0].Score != float32(1.0/61) {
				t.Fatalf("semantic-only fusion = %+v, %v; want decoy at 1/61", hits, err)
			}

			opts.SemanticWeight, opts.LexicalWeight = 0, 1
			opts.RRFK = 10
			opts.PathPrefix, opts.DeclKind = "auth/", "method"
			hits, err = idx.HybridSearch(ctx, "verify jwt", emb, opts)
			if err != nil || len(hits) != 1 || hits[0].ChunkHash != exactHash || hits[0].Score != float32(1.0/11) {
				t.Fatalf("filtered lexical-only fusion = %+v, %v; want exact chunk at 1/11", hits, err)
			}

			opts.Allowed = map[object.Hash]struct{}{decoyHash: {}}
			hits, err = idx.HybridSearch(ctx, "VerifyJWTToken", emb, opts)
			if err != nil || len(hits) != 0 {
				t.Fatalf("disallowed lexical hits = %+v, %v", hits, err)
			}

			opts.Allowed = nil
			opts.MinScore = 1.5
			hits, err = idx.HybridSearch(ctx, "VerifyJWTToken", emb, opts)
			if err != nil || len(hits) != 0 {
				t.Fatalf("hits above impossible similarity threshold = %+v, %v", hits, err)
			}
		})
	}
}

func TestHybridSearchDeterministicTies(t *testing.T) {
	ctx := context.Background()
	idx := NewIndex("", nil)
	emb := hybridTestEmbedder{NewStructuralEmbedder()}
	for _, text := range []string{"first", "second", "third", "fourth"} {
		in := ChunkInput{
			ChunkHash: object.HashObject(object.TypeEntity, []byte(text)),
			Name:      "EqualRank", Path: "example.go", IdentityKey: "EqualRank",
		}
		if _, _, err := idx.UpsertChunk(ctx, in, emb); err != nil {
			t.Fatal(err)
		}
	}
	opts := HybridSearchOptions{}
	want, err := idx.HybridSearch(ctx, "EqualRank", emb, opts)
	if err != nil || len(want) != 4 {
		t.Fatalf("hybrid hits = %+v, %v; want 4", want, err)
	}
	for i := 1; i < len(want); i++ {
		if want[i-1].ChunkHash >= want[i].ChunkHash {
			t.Fatalf("identical records not ordered by hash: %+v", want)
		}
	}
	for range 10 {
		got, err := idx.HybridSearch(ctx, "EqualRank", emb, opts)
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("hybrid hits = %+v, %v; want %+v", got, err, want)
		}
	}
}
