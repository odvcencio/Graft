package entity

import (
	"bytes"
	"fmt"
	"strings"
	"sync"
	"testing"
)

func TestConcurrentExtractRaceFree(t *testing.T) {
	samples := map[string][]byte{
		"a.go":   []byte("package main\n\nimport \"fmt\"\n\nfunc Alpha(x int) int { fmt.Println(x); return x + 1 }\n"),
		"b.py":   []byte("import os\n\ndef beta(x):\n    return os.path.join('a', str(x))\n"),
		"c.rs":   []byte("pub fn gamma(v: i32) -> i32 {\n    v * 2\n}\n"),
		"d.ts":   []byte("export function delta(name: string): string {\n  return `hi ${name}`;\n}\n"),
		"e.c":    []byte("#include <stdio.h>\nint epsilon(int n) { return n + 42; }\n"),
	}

	var wg sync.WaitGroup
	for worker := 0; worker < 16; worker++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for iter := 0; iter < 15; iter++ {
				for name, src := range samples {
					facts, err := ExtractWithFacts(name, src, ExtractOptions{})
					if err != nil {
						t.Errorf("worker %d ExtractWithFacts(%s): %v", id, name, err)
						return
					}
					if !bytes.Equal(Reconstruct(facts.EntityList), src) {
						t.Errorf("worker %d Reconstruct(%s) mismatch", id, name)
						return
					}
				}
			}
		}(worker)
	}
	wg.Wait()
}

func TestSubChunkingThresholdAndByteCoverage(t *testing.T) {
	// Build a switch router exceeding 120 lines.
	var sb strings.Builder
	sb.WriteString("package router\n\nfunc Dispatch(op string, x int) int {\n\tswitch op {\n")
	for i := 0; i < 30; i++ {
		fmt.Fprintf(&sb, "\tcase \"op_%02d\":\n\t\ty := x + %d\n\t\tz := y * 2\n\t\t_ = z\n\t\treturn z\n", i, i)
	}
	sb.WriteString("\tdefault:\n\t\treturn -1\n\t}\n}\n")
	src := []byte(sb.String())

	el, err := Extract("router.go", src)
	if err != nil {
		t.Fatalf("Extract oversized switch: %v", err)
	}
	verifyByteCoverage(t, el)
	verifyUniqueKeys(t, el)

	subCount := 0
	hasParent := false
	for _, e := range el.Entities {
		if e.Kind == KindDeclaration && e.Name == "Dispatch" && !e.IsSubChunk() {
			hasParent = true
		}
		if e.IsSubChunk() {
			subCount++
			if !strings.HasPrefix(e.ParentKey, "decl:function_declaration::Dispatch:") {
				t.Errorf("unexpected ParentKey %q on subchunk %q", e.ParentKey, e.IdentityKey())
			}
		}
	}
	if !hasParent {
		t.Fatalf("expected parent declaration header for Dispatch")
	}
	if subCount != 31 {
		t.Fatalf("expected 31 switch-case sub-chunks (30 cases + default), got %d", subCount)
	}

	// Below threshold (or with DisableSubChunking), Dispatch remains a single declaration.
	elDisabled, err := ExtractWithOptions("router.go", src, ExtractOptions{DisableSubChunking: true})
	if err != nil {
		t.Fatalf("Extract disabled subchunking: %v", err)
	}
	verifyByteCoverage(t, elDisabled)
	declCount := 0
	for _, e := range elDisabled.Entities {
		if e.Kind == KindDeclaration {
			declCount++
		}
	}
	if declCount != 1 {
		t.Fatalf("expected 1 monolithic declaration when DisableSubChunking=true, got %d", declCount)
	}
}

func TestSubChunkingSubtests(t *testing.T) {
	var sb strings.Builder
	sb.WriteString("package suite\n\nimport \"testing\"\n\nfunc TestBigSuite(t *testing.T) {\n")
	for i := 0; i < 28; i++ {
		fmt.Fprintf(&sb, "\tt.Run(\"case_%02d\", func(t *testing.T) {\n\t\tv := %d\n\t\tif v < 0 {\n\t\t\tt.Fatal(v)\n\t\t}\n\t})\n", i, i)
	}
	sb.WriteString("}\n")
	src := []byte(sb.String())

	el, err := Extract("suite_test.go", src)
	if err != nil {
		t.Fatalf("Extract subtests: %v", err)
	}
	verifyByteCoverage(t, el)
	verifyUniqueKeys(t, el)

	subtests := 0
	for _, e := range el.Entities {
		if e.SubChunkKind == "subtest" {
			subtests++
		}
	}
	if subtests != 28 {
		t.Fatalf("expected 28 subtest chunks, got %d", subtests)
	}
}

func TestSkeletonHashAlphaEquivalence(t *testing.T) {
	v1 := []byte("func ProcessOrder(ord *Order) error {\n\t// old comment\n\tif ord == nil {\n\t\treturn ErrNil\n\t}\n\treturn save(ord)\n}\n")
	v2 := []byte("func HandleOrder(item *Order) error {\n\t/* renamed everything and reformatted */\n\tif item == nil { return ErrNil }\n\treturn persist(item)\n}\n")
	// Note: save vs persist are both fresh identifiers at index 4 -> alpha-equivalent skeleton!
	// Changing an operator or literal must change SkeletonHash.
	v3 := []byte("func HandleOrder(item *Order) error {\n\tif item != nil { return ErrNil }\n\treturn persist(item)\n}\n")

	h1 := ComputeSkeletonHash(v1)
	h2 := ComputeSkeletonHash(v2)
	h3 := ComputeSkeletonHash(v3)
	if h1 == "" {
		t.Fatal("empty skeleton hash")
	}
	if h1 != h2 {
		t.Fatalf("expected alpha-renamed + comment-edited functions to share SkeletonHash: %s != %s", h1, h2)
	}
	if h1 == h3 {
		t.Fatalf("expected operator change (== to !=) to alter SkeletonHash")
	}
}

func TestSkeletonHashLanguageAwareAndRustLifetimes(t *testing.T) {
	// Rust lifetimes ('a) must not swallow source to the next single quote.
	rsA := []byte("fn borrow<'a>(x: &'a str) -> &'a str { x }")
	rsB := []byte("fn borrow<'a>(x: &'a str) -> &'a str { other_call(x) }")
	if ComputeSkeletonHashForLanguage("rust", rsA) == ComputeSkeletonHashForLanguage("rust", rsB) {
		t.Fatal("Rust lifetime quote swallowed body tokens and caused skeleton collision")
	}

	// JS '#' must not be treated as a line comment, while Python '#' is.
	jsA := []byte("class C { #secret = 1; get() { return this.#secret } }")
	jsB := []byte("class C { get() { return 0 } }")
	if ComputeSkeletonHashForLanguage("javascript", jsA) == ComputeSkeletonHashForLanguage("javascript", jsB) {
		t.Fatal("JS #private field was stripped as a comment")
	}
	pyA := []byte("def f(x):\n    # old comment\n    return x + 1\n")
	pyB := []byte("def f(y):\n    # totally different comment\n    return y + 1\n")
	if ComputeSkeletonHashForLanguage("python", pyA) != ComputeSkeletonHashForLanguage("python", pyB) {
		t.Fatal("Python # comment should be ignored by skeleton hash")
	}
}

func TestNormalizeSubChunkGranularityPreservesBytes(t *testing.T) {
	var smallBuf, bigBuf strings.Builder
	smallBuf.WriteString("package demo\n\nfunc Dispatch(x int) int {\n\tswitch x {\n")
	bigBuf.WriteString("package demo\n\nfunc Dispatch(x int) int {\n\tswitch x {\n")
	for i := 0; i < 40; i++ {
		line := fmt.Sprintf("\tcase %d:\n\t\treturn %d\n", i, i*2)
		smallBuf.WriteString(line)
		bigBuf.WriteString(line)
	}
	for i := 40; i < 70; i++ {
		bigBuf.WriteString(fmt.Sprintf("\tcase %d:\n\t\treturn %d\n", i, i*2))
	}
	smallBuf.WriteString("\tdefault:\n\t\treturn -1\n\t}\n}\n")
	bigBuf.WriteString("\tdefault:\n\t\treturn -1\n\t}\n}\n")

	smallSrc := []byte(smallBuf.String())
	bigSrc := []byte(bigBuf.String())
	elSmall, err := Extract("dispatch.go", smallSrc)
	if err != nil {
		t.Fatalf("Extract small: %v", err)
	}
	elBig, err := Extract("dispatch.go", bigSrc)
	if err != nil {
		t.Fatalf("Extract big: %v", err)
	}
	norm := NormalizeSubChunkGranularity(elSmall, elBig)
	if string(Reconstruct(norm[1])) != string(bigSrc) {
		t.Fatal("collapsed sub-chunk list did not reconstruct byte-identically")
	}
	for _, e := range norm[1].Entities {
		if e.ParentKey != "" {
			t.Fatalf("expected all sub-chunks collapsed when sibling is monolithic, found %+v", e)
		}
	}
}
