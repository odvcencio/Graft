package coord

import (
	"context"
	"fmt"
	"math"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"unicode"

	"github.com/odvcencio/gotreesitter/grammars"
	"github.com/odvcencio/graft/pkg/codegraph"
	"github.com/odvcencio/graft/pkg/entity"
	"github.com/odvcencio/graft/pkg/object"
	"github.com/odvcencio/graft/pkg/repo"
	"github.com/odvcencio/graft/pkg/tqindex"
)

const (
	defaultDecomposeBudgetTokens      = 4000
	defaultDecomposeHistoryCommits    = 50
	defaultDecomposeSemanticThreshold = float32(0.78)
	maxCoChangeCommitChunks           = 40
	exactPairwiseSemanticLimit        = 400
	approxSemanticTopK                = 16
	klBoundaryCap                     = 128
	klMaxSwapsPerPass                 = 64
)

// CouplingWeights configures the relative channel weights for edges in the
// chunk coupling graph used by Coordinator.Decompose.
type CouplingWeights struct {
	Syntactic float64 `json:"syntactic"`
	Semantic  float64 `json:"semantic"`
	Temporal  float64 `json:"temporal"`
}

// DefaultCouplingWeights returns the default multi-channel coupling weights.
func DefaultCouplingWeights() CouplingWeights {
	return CouplingWeights{
		Syntactic: 3.0,
		Semantic:  1.5,
		Temporal:  2.0,
	}
}

// DecomposeOptions configures automated weighted graph+TQ codebase decomposition.
type DecomposeOptions struct {
	// NumShards sets the target number of Phase-2 implementation shards.
	// When <= 0, the shard count is derived automatically from repository size / 4
	// and total token volume divided by BudgetTokens.
	NumShards int `json:"num_shards,omitempty"`
	// BudgetTokens sets the token budget per Phase-2 work shard (default 4000).
	BudgetTokens int `json:"budget_tokens,omitempty"`
	// HistoryCommits sets how many commits to walk via Repo.Log for temporal
	// co-change coupling. Zero uses the default (50); negative disables history.
	HistoryCommits int `json:"history_commits,omitempty"`
	// PathPrefix optionally restricts decomposition to files under this repo-relative prefix.
	PathPrefix string `json:"path_prefix,omitempty"`
	// SemanticThreshold sets the minimum TurboQuant cosine similarity for semantic
	// coupling edges (default 0.78).
	SemanticThreshold float32 `json:"semantic_threshold,omitempty"`
	// Weights configures channel weights. All-zero uses DefaultCouplingWeights().
	Weights CouplingWeights `json:"weights"`
	// Embedder optionally overrides the TurboQuant embedder (defaults to Tier-0 structural).
	Embedder tqindex.Embedder `json:"-"`
}

// ShardChunk describes one declaration chunk placed in Phase 1 (contracts) or a Phase 2 shard.
type ShardChunk struct {
	ID            string      `json:"id"`
	File          string      `json:"file"`
	PkgDir        string      `json:"pkg_dir,omitempty"`
	Language      string      `json:"language,omitempty"`
	Name          string      `json:"name"`
	Receiver      string      `json:"receiver,omitempty"`
	DeclKind      string      `json:"decl_kind,omitempty"`
	Signature     string      `json:"signature,omitempty"`
	Key           string      `json:"key"`
	ChunkHash     object.Hash `json:"chunk_hash,omitempty"`
	StartLine     int         `json:"start_line,omitempty"`
	EndLine       int         `json:"end_line,omitempty"`
	Tokens        int         `json:"tokens"`
	IsContract    bool        `json:"is_contract,omitempty"`
	ContractScore int         `json:"contract_score,omitempty"`
	Reason        string      `json:"reason,omitempty"`
}

// CouplingEdge records a weighted undirected coupling edge between two chunks.
type CouplingEdge struct {
	From            string  `json:"from"`
	To              string  `json:"to"`
	Weight          float64 `json:"weight"`
	SyntacticWeight float64 `json:"syntactic_weight,omitempty"`
	SemanticWeight  float64 `json:"semantic_weight,omitempty"`
	TemporalWeight  float64 `json:"temporal_weight,omitempty"`
	SemanticCosine  float32 `json:"semantic_cosine,omitempty"`
	CoChangeCount   int     `json:"co_change_count,omitempty"`
}

// WorkShard represents one parallelizable Phase-2 implementation shard.
type WorkShard struct {
	ID               string         `json:"id"`
	Index            int            `json:"index"`
	Chunks           []ShardChunk   `json:"chunks"`
	Files            []string       `json:"files"`
	EstimatedTokens  int            `json:"estimated_tokens"`
	InternalWeight   float64        `json:"internal_weight"`
	CrossShardWeight float64        `json:"cross_shard_weight"`
	CrossShardEdges  []CouplingEdge `json:"cross_shard_edges,omitempty"`
	ContractDeps     []string       `json:"contract_deps,omitempty"`
}

// DecompositionPlan is the complete two-phase codebase decomposition plan.
type DecompositionPlan struct {
	PathPrefix          string          `json:"path_prefix,omitempty"`
	BudgetTokens        int             `json:"budget_tokens"`
	Weights             CouplingWeights `json:"weights"`
	ContractPhase       []ShardChunk    `json:"contract_phase"`
	Shards              []WorkShard     `json:"shards"`
	TotalChunks         int             `json:"total_chunks"`
	ContractCount       int             `json:"contract_count"`
	ShardCount          int             `json:"shard_count"`
	TotalEdgeWeight     float64         `json:"total_edge_weight"`
	CrossShardCutWeight float64         `json:"cross_shard_cut_weight"`
	IsolationRatio      float64         `json:"isolation_ratio"`
	Edges               []CouplingEdge  `json:"edges,omitempty"`
}

// decomposeNode holds internal chunk data including body bytes needed during graph construction.
type decomposeNode struct {
	chunk ShardChunk
	body  string
}

type edgePair struct {
	u, v int // always u < v
}

type edgeAccum struct {
	synWeight     float64
	semWeight     float64
	tempWeight    float64
	semCosine     float32
	coChangeCount int
	tempRaw       float64
}

func (e *edgeAccum) total() float64 {
	return e.synWeight + e.semWeight + e.tempWeight
}

// Decompose analyzes the repository's declaration chunks across all supported
// languages, builds a 3-channel weighted coupling graph (syntactic, TurboQuant
// semantic, temporal co-change), isolates high-fan-in / interface / type contract
// chunks into Phase 1, and partitions remaining implementation chunks into
// min-cut bounded-token parallel work shards in Phase 2.
func (c *Coordinator) Decompose(ctx context.Context, opts DecomposeOptions) (*DecompositionPlan, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if c == nil || c.Repo == nil {
		return nil, fmt.Errorf("decompose: coordinator repository is nil")
	}

	opts = normalizeDecomposeOptions(opts)

	nodes, err := c.collectDecomposeNodes(ctx, opts.PathPrefix)
	if err != nil {
		return nil, fmt.Errorf("decompose: collect declarations: %w", err)
	}

	plan := &DecompositionPlan{
		PathPrefix:     opts.PathPrefix,
		BudgetTokens:   opts.BudgetTokens,
		Weights:        opts.Weights,
		ContractPhase:  []ShardChunk{},
		Shards:         []WorkShard{},
		TotalChunks:    len(nodes),
		IsolationRatio: 1.0,
	}
	if len(nodes) == 0 {
		return plan, nil
	}

	lookup := buildNodeLookup(nodes, c.Repo.RootDir)
	edges := make(map[edgePair]*edgeAccum)
	inDegree := make([]int, len(nodes))
	refFiles := make([]map[string]struct{}, len(nodes))
	for i := range refFiles {
		refFiles[i] = make(map[string]struct{})
	}

	// Channel 1: Syntactic coupling (xrefs + 206-language refs + type/receiver links).
	if opts.Weights.Syntactic > 0 {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		c.addSyntacticCoupling(nodes, lookup, edges, inDegree, refFiles, opts.Weights.Syntactic)
	}

	// Channel 2: Semantic coupling via TurboQuant pairwise cosine similarity.
	if opts.Weights.Semantic > 0 && len(nodes) > 1 {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if err := c.addSemanticCoupling(ctx, nodes, edges, opts.SemanticThreshold, opts.Weights.Semantic, opts.Embedder); err != nil {
			return nil, fmt.Errorf("decompose: semantic coupling: %w", err)
		}
	}

	// Channel 3: Temporal co-change coupling from commit history via Repo.Log.
	if opts.Weights.Temporal > 0 && opts.HistoryCommits > 0 && len(nodes) > 1 {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		c.addTemporalCoupling(ctx, nodes, lookup, edges, opts.HistoryCommits, opts.Weights.Temporal)
	}

	// Phase 1: Contract chunk isolation.
	isContract := classifyContractChunks(nodes, inDegree, refFiles)

	var contractIndices []int
	var implIndices []int
	for i := range nodes {
		if isContract[i] {
			contractIndices = append(contractIndices, i)
		} else {
			implIndices = append(implIndices, i)
		}
	}

	// Sort contract chunks: interfaces/types first, then highest fan-in, then canonical order.
	sort.Slice(contractIndices, func(i, j int) bool {
		a, b := nodes[contractIndices[i]].chunk, nodes[contractIndices[j]].chunk
		aIface := isInterfaceDecl(a)
		bIface := isInterfaceDecl(b)
		if aIface != bIface {
			return aIface
		}
		aType := isTypeOrContractDecl(a)
		bType := isTypeOrContractDecl(b)
		if aType != bType {
			return aType
		}
		if a.ContractScore != b.ContractScore {
			return a.ContractScore > b.ContractScore
		}
		return a.ID < b.ID
	})

	plan.ContractPhase = make([]ShardChunk, 0, len(contractIndices))
	for _, idx := range contractIndices {
		plan.ContractPhase = append(plan.ContractPhase, nodes[idx].chunk)
	}
	plan.ContractCount = len(plan.ContractPhase)

	// Phase 2: Min-cut bounded-token partitioning of implementation chunks.
	shardOfNode := make([]int, len(nodes))
	for i := range shardOfNode {
		shardOfNode[i] = -1
	}

	if len(implIndices) > 0 {
		shardAssign, numShards, err := partitionImplNodes(ctx, nodes, implIndices, edges, opts.NumShards, opts.BudgetTokens)
		if err != nil {
			return nil, fmt.Errorf("decompose: partition shards: %w", err)
		}
		for localIdx, globalIdx := range implIndices {
			shardOfNode[globalIdx] = shardAssign[localIdx]
		}
		plan.Shards = buildWorkShards(nodes, implIndices, shardOfNode, numShards, edges, isContract)
		plan.ShardCount = len(plan.Shards)
	}

	// Compute graph-level edges and quality metrics in deterministic pair order.
	sortedPairs := sortedEdgePairs(edges)
	allEdges := make([]CouplingEdge, 0, len(sortedPairs))
	var totalWeight, cutWeight float64
	for _, pair := range sortedPairs {
		acc := edges[pair]
		w := acc.total()
		if w <= 0 {
			continue
		}
		totalWeight += w
		su, sv := shardOfNode[pair.u], shardOfNode[pair.v]
		if su >= 0 && sv >= 0 && su != sv {
			cutWeight += w
		}
		allEdges = append(allEdges, CouplingEdge{
			From:            nodes[pair.u].chunk.ID,
			To:              nodes[pair.v].chunk.ID,
			Weight:          roundWeight(w),
			SyntacticWeight: roundWeight(acc.synWeight),
			SemanticWeight:  roundWeight(acc.semWeight),
			TemporalWeight:  roundWeight(acc.tempWeight),
			SemanticCosine:  acc.semCosine,
			CoChangeCount:   acc.coChangeCount,
		})
	}
	sort.Slice(allEdges, func(i, j int) bool {
		if allEdges[i].Weight != allEdges[j].Weight {
			return allEdges[i].Weight > allEdges[j].Weight
		}
		if allEdges[i].From != allEdges[j].From {
			return allEdges[i].From < allEdges[j].From
		}
		return allEdges[i].To < allEdges[j].To
	})

	plan.Edges = allEdges
	plan.TotalEdgeWeight = roundWeight(totalWeight)
	plan.CrossShardCutWeight = roundWeight(cutWeight)
	if totalWeight > 0 {
		iso := 1.0 - (cutWeight / totalWeight)
		if iso < 0 {
			iso = 0
		}
		if iso > 1 {
			iso = 1
		}
		plan.IsolationRatio = math.Round(iso*10000) / 10000
	} else {
		plan.IsolationRatio = 1.0
	}

	return plan, nil
}

func normalizeDecomposeOptions(opts DecomposeOptions) DecomposeOptions {
	if opts.BudgetTokens <= 0 {
		opts.BudgetTokens = defaultDecomposeBudgetTokens
	}
	if opts.HistoryCommits == 0 {
		opts.HistoryCommits = defaultDecomposeHistoryCommits
	} else if opts.HistoryCommits < 0 {
		opts.HistoryCommits = 0
	}
	if opts.SemanticThreshold <= 0 {
		opts.SemanticThreshold = defaultDecomposeSemanticThreshold
	}
	if opts.Weights == (CouplingWeights{}) {
		opts.Weights = DefaultCouplingWeights()
	}
	opts.PathPrefix = normalizePathPrefix(opts.PathPrefix)
	return opts
}

func normalizePathPrefix(p string) string {
	p = filepath.ToSlash(strings.TrimSpace(p))
	p = strings.TrimPrefix(p, "./")
	p = strings.TrimPrefix(p, "/")
	p = strings.TrimSuffix(p, "/")
	if p == "." {
		return ""
	}
	return p
}

func matchesPathPrefix(relPath, prefix string) bool {
	if prefix == "" {
		return true
	}
	return relPath == prefix || strings.HasPrefix(relPath, prefix+"/")
}

func (c *Coordinator) collectDecomposeNodes(ctx context.Context, pathPrefix string) ([]decomposeNode, error) {
	// Prefer persisted HEAD chunks via FlattenTree + ReadOrExtractEntityList.
	if headHash, err := c.Repo.ResolveRef("HEAD"); err == nil && headHash != "" {
		if commit, cErr := c.Repo.Store.ReadCommit(headHash); cErr == nil && commit.TreeHash != "" {
			entries, fErr := c.Repo.FlattenTree(commit.TreeHash)
			if fErr == nil {
				return c.collectNodesFromTreeEntries(ctx, entries, pathPrefix)
			}
		}
	}
	// Fallback for unborn repositories with working-tree files.
	return c.collectNodesFromWorktree(ctx, pathPrefix)
}

func (c *Coordinator) collectNodesFromTreeEntries(ctx context.Context, entries []repo.TreeFileEntry, pathPrefix string) ([]decomposeNode, error) {
	var nodes []decomposeNode
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if entry.BlobHash == "" || entry.Mode == object.TreeModeModule {
			continue
		}
		rel := filepath.ToSlash(entry.Path)
		if !matchesPathPrefix(rel, pathPrefix) {
			continue
		}
		langEntry := grammars.DetectLanguage(rel)
		if langEntry == nil || entity.IsDataFormat(langEntry.Name) {
			continue
		}
		el, _, err := c.Repo.ReadOrExtractEntityList(entry)
		if err != nil || el == nil {
			continue
		}
		type persistedMeta struct {
			chunkHash object.Hash
			bodyHash  string
		}
		var persistedByKey map[string]persistedMeta
		if entry.EntityListHash != "" {
			if elo, lErr := c.Repo.Store.ReadEntityList(entry.EntityListHash); lErr == nil && len(elo.EntityRefs) == len(el.Entities) {
				persistedByKey = make(map[string]persistedMeta, len(el.Entities))
				for i := range el.Entities {
					orig := &el.Entities[i]
					if orig.Kind == entity.KindDeclaration && !orig.IsSubChunk() && orig.Name != "" {
						persistedByKey[orig.IdentityKey()] = persistedMeta{
							chunkHash: elo.EntityRefs[i],
							bodyHash:  orig.BodyHash,
						}
					}
				}
			}
		}
		// Collapse sub-chunks back into their parent declaration so >120-line
		// declarations retain their full body, token count, and EndLine span.
		el = entity.CollapseSubChunks(el, nil)
		for i := range el.Entities {
			ent := &el.Entities[i]
			if ent.Kind != entity.KindDeclaration || ent.IsSubChunk() || ent.Name == "" {
				continue
			}
			var ch object.Hash
			if pm, ok := persistedByKey[ent.IdentityKey()]; ok && pm.bodyHash == ent.BodyHash {
				ch = pm.chunkHash
			}
			if ch == "" {
				ch = deriveEntityChunkHash(ent)
			}
			nodes = append(nodes, makeDecomposeNode(rel, el.Language, ent, ch))
		}
	}
	sortDecomposeNodes(nodes)
	return nodes, nil
}

func (c *Coordinator) collectNodesFromWorktree(ctx context.Context, pathPrefix string) ([]decomposeNode, error) {
	var nodes []decomposeNode
	err := filepath.Walk(c.Repo.RootDir, func(filePath string, info os.FileInfo, walkErr error) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if walkErr != nil {
			return nil
		}
		base := filepath.Base(filePath)
		if info.IsDir() {
			if strings.HasPrefix(base, ".") || base == "vendor" || base == "node_modules" || base == "testdata" {
				return filepath.SkipDir
			}
			return nil
		}
		rel, rErr := filepath.Rel(c.Repo.RootDir, filePath)
		if rErr != nil {
			return nil
		}
		rel = filepath.ToSlash(rel)
		if !matchesPathPrefix(rel, pathPrefix) {
			return nil
		}
		langEntry := grammars.DetectLanguage(rel)
		if langEntry == nil || entity.IsDataFormat(langEntry.Name) {
			return nil
		}
		src, rErr := os.ReadFile(filePath)
		if rErr != nil {
			return nil
		}
		el, eErr := entity.Extract(rel, src)
		if eErr != nil || el == nil {
			return nil
		}
		el = entity.CollapseSubChunks(el, nil)
		for i := range el.Entities {
			ent := &el.Entities[i]
			if ent.Kind != entity.KindDeclaration || ent.IsSubChunk() || ent.Name == "" {
				continue
			}
			nodes = append(nodes, makeDecomposeNode(rel, el.Language, ent, deriveEntityChunkHash(ent)))
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	sortDecomposeNodes(nodes)
	return nodes, nil
}

func makeDecomposeNode(relPath, lang string, ent *entity.Entity, chunkHash object.Hash) decomposeNode {
	body := string(ent.Body)
	toks := codegraph.EstimateTokens(body)
	if toks < 1 {
		toks = 1
	}
	pkgDir := path.Dir(relPath)
	if pkgDir == "." {
		pkgDir = ""
	}
	key := ent.IdentityKey()
	return decomposeNode{
		chunk: ShardChunk{
			ID:        relPath + "::" + key,
			File:      relPath,
			PkgDir:    pkgDir,
			Language:  lang,
			Name:      ent.Name,
			Receiver:  ent.Receiver,
			DeclKind:  ent.DeclKind,
			Signature: ent.Signature,
			Key:       key,
			ChunkHash: chunkHash,
			StartLine: ent.StartLine,
			EndLine:   ent.EndLine,
			Tokens:    toks,
		},
		body: body,
	}
}

func deriveEntityChunkHash(ent *entity.Entity) object.Hash {
	eObj := &object.EntityObj{
		Kind:          ent.Kind.String(),
		DeclKind:      ent.DeclKind,
		Name:          ent.Name,
		Receiver:      ent.Receiver,
		Body:          ent.Body,
		BodyHash:      object.Hash(ent.BodyHash),
		SignatureHash: ent.SignatureHash,
		SkeletonHash:  ent.SkeletonHash,
		IdentityKey:   ent.IdentityKey(),
		Ordinal:       ent.Ordinal,
		Signature:     ent.Signature,
		StartLine:     ent.StartLine,
		EndLine:       ent.EndLine,
		ParentKey:     ent.ParentKey,
		SubChunkKind:  ent.SubChunkKind,
		SubChunkLabel: ent.SubChunkLabel,
	}
	return object.HashObject(object.TypeEntity, object.MarshalEntity(eObj))
}

func sortDecomposeNodes(nodes []decomposeNode) {
	sort.Slice(nodes, func(i, j int) bool {
		a, b := nodes[i].chunk, nodes[j].chunk
		if a.File != b.File {
			return a.File < b.File
		}
		if a.StartLine != b.StartLine {
			return a.StartLine < b.StartLine
		}
		return a.Key < b.Key
	})
}

type nodeLookup struct {
	modulePath       string
	byFileAndKey     map[string]int
	byFileAndDisplay map[string][]int
	byFileAndName    map[string][]int
	byQualified      map[string][]int
	byBareName       map[string][]int
	byFile           map[string][]int
	typesByName      map[string][]int
}

func buildNodeLookup(nodes []decomposeNode, repoRoot string) *nodeLookup {
	modulePath := ""
	if deps, err := codegraph.ParseGoModDeps(filepath.Join(repoRoot, "go.mod")); err == nil {
		modulePath = deps.Module
	}
	l := &nodeLookup{
		modulePath:       modulePath,
		byFileAndKey:     make(map[string]int, len(nodes)),
		byFileAndDisplay: make(map[string][]int, len(nodes)),
		byFileAndName:    make(map[string][]int, len(nodes)),
		byQualified:      make(map[string][]int, len(nodes)*2),
		byBareName:       make(map[string][]int, len(nodes)),
		byFile:           make(map[string][]int),
		typesByName:      make(map[string][]int),
	}
	for i := range nodes {
		ch := nodes[i].chunk
		l.byFileAndKey[ch.File+"\x00"+ch.Key] = i
		l.byFileAndName[ch.File+"\x00"+ch.Name] = append(l.byFileAndName[ch.File+"\x00"+ch.Name], i)
		disp := displayNameForChunk(ch)
		l.byFileAndDisplay[ch.File+"\x00"+disp] = append(l.byFileAndDisplay[ch.File+"\x00"+disp], i)
		l.byBareName[ch.Name] = append(l.byBareName[ch.Name], i)
		l.byFile[ch.File] = append(l.byFile[ch.File], i)

		if isTypeOrContractDecl(ch) && len(ch.Name) >= 3 {
			l.typesByName[ch.Name] = append(l.typesByName[ch.Name], i)
		}

		// Register qualified symbol forms for cross-file xref matching.
		if ch.Language == "go" {
			q := codegraph.QualifiedSymbolName(modulePath, ch.PkgDir, ch.Name)
			l.byQualified[q] = append(l.byQualified[q], i)
			if ch.PkgDir != "" {
				l.byQualified[ch.PkgDir+"."+ch.Name] = append(l.byQualified[ch.PkgDir+"."+ch.Name], i)
			}
		} else {
			fileNoExt := strings.TrimSuffix(ch.File, path.Ext(ch.File))
			baseNoExt := path.Base(fileNoExt)
			l.byQualified[fileNoExt+"."+ch.Name] = append(l.byQualified[fileNoExt+"."+ch.Name], i)
			if baseNoExt != "" && baseNoExt != fileNoExt {
				l.byQualified[baseNoExt+"."+ch.Name] = append(l.byQualified[baseNoExt+"."+ch.Name], i)
			}
			if ch.PkgDir != "" {
				l.byQualified[ch.PkgDir+"."+ch.Name] = append(l.byQualified[ch.PkgDir+"."+ch.Name], i)
			}
		}
	}
	return l
}

func (l *nodeLookup) resolveCallerBySite(file, entityDisp string, line int, nodes []decomposeNode) (int, bool) {
	if entityDisp != "" && entityDisp != "<top-level>" {
		if cands := l.byFileAndDisplay[file+"\x00"+entityDisp]; len(cands) > 0 {
			return pickClosestByLine(cands, line, nodes), true
		}
		if cands := l.byFileAndName[file+"\x00"+entityDisp]; len(cands) > 0 {
			return pickClosestByLine(cands, line, nodes), true
		}
	}
	if line > 0 {
		for _, idx := range l.byFile[file] {
			ch := nodes[idx].chunk
			if ch.StartLine > 0 && line >= ch.StartLine && line <= ch.EndLine {
				return idx, true
			}
		}
	}
	return -1, false
}

func (l *nodeLookup) resolveCallerByRefSite(site codegraph.RefSite, nodes []decomposeNode) (int, bool) {
	fromKey := site.FromEntity
	if subIdx := strings.Index(fromKey, "#sub:"); subIdx >= 0 {
		fromKey = fromKey[:subIdx]
	}
	if idx, ok := l.byFileAndKey[site.File+"\x00"+fromKey]; ok {
		return idx, true
	}
	if name := codegraph.DeclNameFromIdentityKey(fromKey); name != "" {
		if cands := l.byFileAndName[site.File+"\x00"+name]; len(cands) > 0 {
			return pickClosestByLine(cands, site.Line, nodes), true
		}
	}
	return l.resolveCallerBySite(site.File, "", site.Line, nodes)
}

func pickClosestByLine(cands []int, line int, nodes []decomposeNode) int {
	if len(cands) == 1 || line <= 0 {
		return cands[0]
	}
	for _, idx := range cands {
		ch := nodes[idx].chunk
		if ch.StartLine > 0 && line >= ch.StartLine && line <= ch.EndLine {
			return idx
		}
	}
	return cands[0]
}

func displayNameForChunk(ch ShardChunk) string {
	if recv := normalizeDecomposeReceiver(ch.Receiver); recv != "" {
		return recv + "." + ch.Name
	}
	return ch.Name
}

func normalizeDecomposeReceiver(recv string) string {
	s := strings.TrimSpace(recv)
	s = strings.TrimPrefix(s, "(")
	s = strings.TrimSuffix(s, ")")
	fields := strings.Fields(s)
	if len(fields) == 0 {
		return ""
	}
	typePart := fields[len(fields)-1]
	typePart = strings.TrimLeft(typePart, "*")
	if idx := strings.IndexByte(typePart, '['); idx > 0 {
		typePart = typePart[:idx]
	}
	return typePart
}

// Channel 1: Syntactic coupling from codegraph XrefIndex, RefIndex, and type/receiver references.
func (c *Coordinator) addSyntacticCoupling(
	nodes []decomposeNode,
	lookup *nodeLookup,
	edges map[edgePair]*edgeAccum,
	inDegree []int,
	refFiles []map[string]struct{},
	synWeight float64,
) {
	type dirEdge struct{ from, to int }
	seenDir := make(map[dirEdge]struct{})

	recordSyn := func(caller, callee int) {
		if caller == callee || caller < 0 || callee < 0 {
			return
		}
		de := dirEdge{from: caller, to: callee}
		if _, dup := seenDir[de]; dup {
			return
		}
		seenDir[de] = struct{}{}
		inDegree[callee]++
		refFiles[callee][nodes[caller].chunk.File] = struct{}{}
		acc := getOrCreateEdge(edges, caller, callee)
		acc.synWeight += synWeight
	}

	// 1a. Import-qualified cross-file / cross-package xrefs.
	if xrefIdx, err := codegraph.LoadOrBuildXrefIndex(c.Repo); err == nil && xrefIdx != nil {
		qualKeys := make([]string, 0, len(xrefIdx.Refs))
		for q := range xrefIdx.Refs {
			qualKeys = append(qualKeys, q)
		}
		sort.Strings(qualKeys)

		for _, qual := range qualKeys {
			targets := lookup.byQualified[qual]
			if len(targets) == 0 {
				continue
			}
			for _, site := range xrefIdx.Refs[qual] {
				caller, ok := lookup.resolveCallerBySite(site.File, site.Entity, site.Line, nodes)
				if !ok {
					continue
				}
				for _, callee := range targets {
					recordSyn(caller, callee)
				}
			}
		}
	}

	// 1b. 206-language intra-repo call references.
	if refIdx, err := codegraph.LoadOrBuildRefIndex(c.Repo); err == nil && refIdx != nil {
		callees := make([]string, 0, len(refIdx.ByCallee))
		for name := range refIdx.ByCallee {
			callees = append(callees, name)
		}
		sort.Strings(callees)

		for _, calleeName := range callees {
			allCands := lookup.byBareName[calleeName]
			if len(allCands) == 0 {
				continue
			}
			for _, site := range refIdx.ByCallee[calleeName] {
				caller, ok := lookup.resolveCallerByRefSite(site, nodes)
				if !ok {
					continue
				}
				callerChunk := nodes[caller].chunk
				resolved := resolveRefCandidates(caller, callerChunk, allCands, nodes)
				for _, callee := range resolved {
					recordSyn(caller, callee)
				}
			}
		}
	}

	// 1c. Receiver & type/interface references (captures struct/interface/type contracts
	// referenced in signatures, method receivers, and same-package declarations).
	for caller := range nodes {
		ch := nodes[caller].chunk

		// Method receiver -> receiver type declaration in same package.
		if recvType := normalizeDecomposeReceiver(ch.Receiver); recvType != "" {
			for _, cand := range lookup.typesByName[recvType] {
				if cand != caller && nodes[cand].chunk.PkgDir == ch.PkgDir && nodes[cand].chunk.Language == ch.Language {
					recordSyn(caller, cand)
				}
			}
		}

		// Identifier tokens in signature (and body for same-package / unambiguous types).
		sigIdents := extractCodeIdentifiers(ch.Signature)
		for _, tok := range sigIdents {
			cands := lookup.typesByName[tok]
			if len(cands) == 0 {
				continue
			}
			for _, cand := range resolveTypeCandidates(caller, ch, cands, nodes) {
				recordSyn(caller, cand)
			}
		}
		bodyIdents := extractCodeIdentifiers(nodes[caller].body)
		for _, tok := range bodyIdents {
			cands := lookup.typesByName[tok]
			if len(cands) == 0 {
				continue
			}
			for _, cand := range resolveSamePkgTypeCandidates(caller, ch, cands, nodes) {
				recordSyn(caller, cand)
			}
		}
	}
}

func resolveRefCandidates(caller int, callerChunk ShardChunk, allCands []int, nodes []decomposeNode) []int {
	var samePkg []int
	var sameLang []int
	for _, cand := range allCands {
		if cand == caller {
			continue
		}
		cc := nodes[cand].chunk
		if cc.Language != callerChunk.Language {
			continue
		}
		if cc.PkgDir == callerChunk.PkgDir {
			samePkg = append(samePkg, cand)
		}
		sameLang = append(sameLang, cand)
	}
	if len(samePkg) > 0 {
		return samePkg
	}
	// Cross-package bare match only when unambiguous (avoids false positives on common names like New/Close).
	if len(sameLang) > 0 && len(sameLang) <= 2 {
		return sameLang
	}
	return nil
}

func resolveTypeCandidates(caller int, callerChunk ShardChunk, cands []int, nodes []decomposeNode) []int {
	var samePkg []int
	var sameLangExported []int
	for _, cand := range cands {
		if cand == caller {
			continue
		}
		cc := nodes[cand].chunk
		if cc.Language != callerChunk.Language {
			continue
		}
		if cc.PkgDir == callerChunk.PkgDir {
			samePkg = append(samePkg, cand)
		} else if codegraph.IsSymbolExported(cc.Language, cc.Name, cc.DeclKind, []byte(nodes[cand].body)) {
			sameLangExported = append(sameLangExported, cand)
		}
	}
	if len(samePkg) > 0 {
		return samePkg
	}
	if len(sameLangExported) == 1 {
		return sameLangExported
	}
	return nil
}

func resolveSamePkgTypeCandidates(caller int, callerChunk ShardChunk, cands []int, nodes []decomposeNode) []int {
	var out []int
	for _, cand := range cands {
		if cand == caller {
			continue
		}
		cc := nodes[cand].chunk
		if cc.Language == callerChunk.Language && cc.PkgDir == callerChunk.PkgDir {
			out = append(out, cand)
		}
	}
	return out
}

func extractCodeIdentifiers(s string) []string {
	if s == "" {
		return nil
	}
	seen := make(map[string]struct{})
	var out []string
	start := -1
	for i, r := range s {
		if unicode.IsLetter(r) || r == '_' || (start >= 0 && unicode.IsDigit(r)) {
			if start < 0 {
				start = i
			}
			continue
		}
		if start >= 0 {
			tok := s[start:i]
			if len(tok) >= 3 {
				if _, ok := seen[tok]; !ok {
					seen[tok] = struct{}{}
					out = append(out, tok)
				}
			}
			start = -1
		}
	}
	if start >= 0 {
		tok := s[start:]
		if len(tok) >= 3 {
			if _, ok := seen[tok]; !ok {
				seen[tok] = struct{}{}
				out = append(out, tok)
			}
		}
	}
	return out
}

// Channel 2: Semantic coupling via TurboQuant pairwise cosine similarity.
func (c *Coordinator) addSemanticCoupling(
	ctx context.Context,
	nodes []decomposeNode,
	edges map[edgePair]*edgeAccum,
	threshold float32,
	semWeight float64,
	emb tqindex.Embedder,
) error {
	usePersisted := emb == nil
	if emb == nil {
		emb = tqindex.NewStructuralEmbedder()
	}

	// Open persisted GTQV index read-only when present; embed missing chunks in an
	// ephemeral in-memory TurboQuant index so Decompose has zero disk side effects.
	var persistedIdx *tqindex.Index
	if usePersisted {
		persistedIdx, _ = c.Repo.OpenVectorIndex()
	}
	ephemeralIdx := tqindex.NewIndex("", tqindex.DefaultCodec())

	vecs := make([][]float32, len(nodes))
	hashToNode := make(map[object.Hash]int, len(nodes))

	for i := range nodes {
		if err := ctx.Err(); err != nil {
			return err
		}
		ch := nodes[i].chunk
		// Reuse persisted vector when available and caller did not override embedder.
		if persistedIdx != nil && ch.ChunkHash != "" {
			if v, ok := persistedIdx.ReconstructVector(ch.ChunkHash); ok && len(v) > 0 {
				vecs[i] = v
				if rec, okRec := persistedIdx.Get(ch.ChunkHash); okRec && !rec.IsDelta {
					if _, dup := hashToNode[ch.ChunkHash]; !dup {
						ephemeralIdx.UpsertRecord(rec)
						hashToNode[ch.ChunkHash] = i
						continue
					}
				}
			}
		}
		in := tqindex.ChunkInput{
			ChunkHash:   ch.ChunkHash,
			Path:        ch.File,
			IdentityKey: ch.Key,
			Name:        ch.Name,
			DeclKind:    ch.DeclKind,
			Signature:   ch.Signature,
			Body:        nodes[i].body,
			Language:    ch.Language,
		}
		// Ensure unique key in ephemeral index even if two chunks share identical body hash.
		if _, exists := hashToNode[in.ChunkHash]; exists || in.ChunkHash == "" {
			in.ChunkHash = object.Hash(fmt.Sprintf("node-%d", i))
		}
		if _, _, err := ephemeralIdx.UpsertChunk(ctx, in, emb); err != nil {
			return err
		}
		if vecs[i] == nil {
			v, _ := ephemeralIdx.ReconstructVector(in.ChunkHash)
			vecs[i] = v
		}
		hashToNode[in.ChunkHash] = i
	}

	if len(nodes) <= exactPairwiseSemanticLimit {
		for i := 0; i < len(nodes); i++ {
			if len(vecs[i]) == 0 {
				continue
			}
			for j := i + 1; j < len(nodes); j++ {
				if len(vecs[j]) == 0 {
					continue
				}
				_, cos := tqindex.ComputeDrift(vecs[i], vecs[j])
				if cos >= threshold {
					acc := getOrCreateEdge(edges, i, j)
					acc.semWeight += semWeight * float64(cos)
					if cos > acc.semCosine {
						acc.semCosine = cos
					}
				}
			}
		}
		return nil
	}

	// Large repository path: use TurboQuant Matryoshka two-stage funnel top-K search.
	seenPair := make(map[edgePair]struct{})
	for i := 0; i < len(nodes); i++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		if len(vecs[i]) == 0 {
			continue
		}
		hits := ephemeralIdx.SearchByVector(vecs[i], tqindex.SearchOptions{
			TopK:     approxSemanticTopK,
			MinScore: threshold,
		})
		for _, h := range hits {
			j, ok := hashToNode[h.ChunkHash]
			if !ok || j == i {
				continue
			}
			p := canonicalPair(i, j)
			if _, dup := seenPair[p]; dup {
				continue
			}
			seenPair[p] = struct{}{}
			_, cos := tqindex.ComputeDrift(vecs[i], vecs[j])
			if cos < threshold {
				continue
			}
			acc := getOrCreateEdge(edges, i, j)
			acc.semWeight += semWeight * float64(cos)
			if cos > acc.semCosine {
				acc.semCosine = cos
			}
		}
	}
	return nil
}

// Channel 3: Temporal co-change coupling from commit history via Repo.Log.
func (c *Coordinator) addTemporalCoupling(
	ctx context.Context,
	nodes []decomposeNode,
	lookup *nodeLookup,
	edges map[edgePair]*edgeAccum,
	historyCommits int,
	tempWeight float64,
) {
	headHash, err := c.Repo.ResolveRef("HEAD")
	if err != nil || headHash == "" {
		return
	}
	commits, err := c.Repo.Log(headHash, historyCommits)
	if err != nil || len(commits) == 0 {
		return
	}

	var touchedPairs []edgePair
	pairSeen := make(map[edgePair]struct{})

	for step, cm := range commits {
		if ctx.Err() != nil {
			return
		}
		// Skip root commit because initial repository import touches every chunk at once.
		if len(cm.Parents) == 0 {
			continue
		}
		parentCommit, err := c.Repo.Store.ReadCommit(cm.Parents[0])
		if err != nil {
			continue
		}
		changed := c.changedNodeIndicesBetweenTrees(parentCommit.TreeHash, cm.TreeHash, lookup)
		if len(changed) < 2 || len(changed) > maxCoChangeCommitChunks {
			continue
		}
		recency := 1.0 / (1.0 + 0.05*float64(step))
		sizeFactor := 2.0 / float64(len(changed))
		contrib := recency * sizeFactor

		for i := 0; i < len(changed); i++ {
			for j := i + 1; j < len(changed); j++ {
				p := canonicalPair(changed[i], changed[j])
				acc := getOrCreateEdge(edges, p.u, p.v)
				acc.coChangeCount++
				acc.tempRaw += contrib
				if _, ok := pairSeen[p]; !ok {
					pairSeen[p] = struct{}{}
					touchedPairs = append(touchedPairs, p)
				}
			}
		}
	}

	maxTemp := tempWeight * 5.0
	for _, p := range touchedPairs {
		acc := edges[p]
		w := tempWeight * acc.tempRaw
		if w > maxTemp {
			w = maxTemp
		}
		acc.tempWeight = w
	}
}

func (c *Coordinator) changedNodeIndicesBetweenTrees(oldTree, newTree object.Hash, lookup *nodeLookup) []int {
	oldEntries, err := c.Repo.FlattenTree(oldTree)
	if err != nil {
		return nil
	}
	newEntries, err := c.Repo.FlattenTree(newTree)
	if err != nil {
		return nil
	}
	oldMap := make(map[string]repo.TreeFileEntry, len(oldEntries))
	for _, e := range oldEntries {
		oldMap[e.Path] = e
	}

	seenIdx := make(map[int]struct{})
	var out []int
	addIdx := func(idx int) {
		if _, dup := seenIdx[idx]; !dup {
			seenIdx[idx] = struct{}{}
			out = append(out, idx)
		}
	}

	for _, newEntry := range newEntries {
		rel := filepath.ToSlash(newEntry.Path)
		if len(lookup.byFile[rel]) == 0 {
			continue
		}
		oldEntry, existed := oldMap[newEntry.Path]
		if existed && oldEntry.BlobHash == newEntry.BlobHash {
			continue
		}
		var oldEL *entity.EntityList
		if existed {
			oldEL, _, _ = c.Repo.ReadOrExtractEntityList(oldEntry)
			oldEL = entity.CollapseSubChunks(oldEL, nil)
		}
		newEL, _, _ := c.Repo.ReadOrExtractEntityList(newEntry)
		newEL = entity.CollapseSubChunks(newEL, nil)
		changes := diffEntityListsForCoord(rel, oldEL, newEL)
		for _, ch := range changes {
			if idx, ok := lookup.byFileAndKey[rel+"\x00"+ch.Key]; ok {
				addIdx(idx)
			} else if name := extractNameFromKey(ch.Key); name != "" {
				for _, idx := range lookup.byFileAndName[rel+"\x00"+name] {
					addIdx(idx)
				}
			}
		}
	}
	sort.Ints(out)
	return out
}

// Phase 1: Contract Chunk Isolation.
func classifyContractChunks(nodes []decomposeNode, inDegree []int, refFiles []map[string]struct{}) []bool {
	isContract := make([]bool, len(nodes))
	var hubCandidates []int

	for i := range nodes {
		ch := &nodes[i].chunk
		extFiles := 0
		for f := range refFiles[i] {
			if f != ch.File {
				extFiles++
			}
		}
		deg := inDegree[i]
		ch.ContractScore = deg

		exported := codegraph.IsSymbolExported(ch.Language, ch.Name, ch.DeclKind, []byte(nodes[i].body))

		switch {
		case isInterfaceDecl(*ch) && (deg >= 1 || exported):
			isContract[i] = true
			ch.IsContract = true
			ch.Reason = "interface/trait contract"
		case isTypeOrContractDecl(*ch) && (extFiles >= 1 || deg >= 2):
			isContract[i] = true
			ch.IsContract = true
			if extFiles >= 1 {
				ch.Reason = fmt.Sprintf("shared type contract referenced across %d external file(s)", extFiles)
			} else {
				ch.Reason = fmt.Sprintf("shared type contract (fan-in=%d)", deg)
			}
		case extFiles >= 2 && deg >= 3:
			hubCandidates = append(hubCandidates, i)
		}
	}

	// Promote high-fan-in hub declarations while preserving implementation chunks for Phase 2.
	if len(hubCandidates) > 0 {
		sort.Slice(hubCandidates, func(i, j int) bool {
			a, b := hubCandidates[i], hubCandidates[j]
			if inDegree[a] != inDegree[b] {
				return inDegree[a] > inDegree[b]
			}
			return nodes[a].chunk.ID < nodes[b].chunk.ID
		})
		maxHubs := len(nodes) / 3
		if maxHubs < 1 {
			maxHubs = 1
		}
		for k, idx := range hubCandidates {
			if k >= maxHubs {
				break
			}
			isContract[idx] = true
			nodes[idx].chunk.IsContract = true
			nodes[idx].chunk.Reason = fmt.Sprintf("high-fan-in cross-file contract (fan-in=%d)", inDegree[idx])
		}
	}

	return isContract
}

func isInterfaceDecl(ch ShardChunk) bool {
	dk := strings.ToLower(ch.DeclKind)
	if strings.Contains(dk, "interface") || strings.Contains(dk, "trait") || strings.Contains(dk, "protocol") {
		return true
	}
	sigLower := strings.ToLower(strings.TrimSpace(ch.Signature))
	if dk == "type_declaration" || dk == "type_spec" || dk == "export_statement" {
		if strings.Contains(sigLower, "interface ") || strings.HasSuffix(sigLower, "interface") || strings.Contains(sigLower, "interface{") {
			return true
		}
	}
	if dk == "class_definition" && (strings.Contains(sigLower, "(protocol)") || strings.Contains(sigLower, "(abc)")) {
		return true
	}
	return false
}

func isTypeOrContractDecl(ch ShardChunk) bool {
	if isInterfaceDecl(ch) {
		return true
	}
	dk := strings.ToLower(ch.DeclKind)
	if strings.Contains(dk, "type_declaration") ||
		strings.Contains(dk, "type_spec") ||
		strings.Contains(dk, "type_alias") ||
		strings.Contains(dk, "type_item") ||
		strings.Contains(dk, "struct") ||
		strings.Contains(dk, "enum") ||
		strings.Contains(dk, "record_declaration") {
		return true
	}
	sigLower := strings.ToLower(strings.TrimSpace(ch.Signature))
	if dk == "export_statement" {
		if strings.HasPrefix(sigLower, "export type ") ||
			strings.HasPrefix(sigLower, "export enum ") ||
			strings.HasPrefix(sigLower, "export interface ") ||
			strings.HasPrefix(sigLower, "export declare interface ") ||
			strings.HasPrefix(sigLower, "export declare type ") {
			return true
		}
	}
	if dk == "class_definition" {
		if strings.Contains(sigLower, "typeddict") ||
			strings.Contains(sigLower, "basemodel") ||
			strings.Contains(sigLower, "namedtuple") ||
			strings.Contains(sigLower, "enum") {
			return true
		}
	}
	return false
}

// Phase 2: Greedy Modularity Clustering + Fiduccia-Mattheyses / KL Refinement.
type neighborEdge struct {
	to int
	w  float64
}

func partitionImplNodes(
	ctx context.Context,
	nodes []decomposeNode,
	implIndices []int,
	edges map[edgePair]*edgeAccum,
	requestedShards int,
	budgetTokens int,
) ([]int, int, error) {
	if err := ctx.Err(); err != nil {
		return nil, 0, err
	}
	m := len(implIndices)
	if m == 0 {
		return nil, 0, nil
	}

	globalToLocal := make(map[int]int, m)
	tok := make([]int, m)
	totalTokens := 0
	maxTok := 0
	for i, g := range implIndices {
		globalToLocal[g] = i
		tok[i] = nodes[g].chunk.Tokens
		totalTokens += tok[i]
		if tok[i] > maxTok {
			maxTok = tok[i]
		}
	}

	allowGrow := requestedShards <= 0
	numShards := requestedShards
	if numShards <= 0 {
		byCount := (m + 3) / 4
		if byCount < 1 {
			byCount = 1
		}
		byTokens := (totalTokens + budgetTokens - 1) / budgetTokens
		if byTokens > byCount {
			numShards = byTokens
		} else {
			numShards = byCount
		}
	}
	if numShards < 1 {
		numShards = 1
	}
	if numShards > m {
		numShards = m
	}

	assign := make([]int, m)
	if numShards == 1 && !allowGrow {
		return assign, 1, nil
	}
	if numShards == 1 && totalTokens <= budgetTokens {
		return assign, 1, nil
	}

	// Build local adjacency list for implementation subgraph in deterministic pair order.
	adj := make([][]neighborEdge, m)
	deg := make([]float64, m)
	var twoM float64
	for _, pair := range sortedEdgePairs(edges) {
		acc := edges[pair]
		w := acc.total()
		if w <= 0 {
			continue
		}
		lu, okU := globalToLocal[pair.u]
		lv, okV := globalToLocal[pair.v]
		if !okU || !okV || lu == lv {
			continue
		}
		adj[lu] = append(adj[lu], neighborEdge{to: lv, w: w})
		adj[lv] = append(adj[lv], neighborEdge{to: lu, w: w})
		deg[lu] += w
		deg[lv] += w
		twoM += 2 * w
	}
	for i := range adj {
		sort.Slice(adj[i], func(a, b int) bool { return adj[i][a].to < adj[i][b].to })
	}

	// Compute effective per-shard cap balancing budgetTokens and shard balance.
	ideal := float64(totalTokens) / float64(numShards)
	balanceCap := int(math.Ceil(ideal * 1.85))
	if balanceCap < maxTok {
		balanceCap = maxTok
	}
	effectiveCap := budgetTokens
	if balanceCap < effectiveCap {
		effectiveCap = balanceCap
	}
	// If strict budget is mathematically impossible for fixed requested shards, relax gracefully.
	if !allowGrow && effectiveCap*numShards < totalTokens {
		effectiveCap = int(math.Ceil(ideal*1.25)) + maxTok
	}

	// Step 1: Greedy modularity agglomerative communities within effectiveCap.
	communities, err := greedyModularityCommunities(ctx, m, tok, adj, deg, twoM, numShards, effectiveCap)
	if err != nil {
		return nil, 0, err
	}

	// Step 2: Pack communities into initial shards (growing shard count in auto mode when needed to honor BudgetTokens).
	assign, numShards = packCommunitiesToShards(communities, m, tok, adj, numShards, budgetTokens, effectiveCap, allowGrow)

	// Step 3: Fiduccia-Mattheyses local-move + bounded boundary pairwise-swap refinement.
	if numShards > 1 {
		if allowGrow {
			effectiveCap = budgetTokens
		}
		if err := refinePartitionFM(ctx, assign, m, tok, adj, numShards, budgetTokens, effectiveCap); err != nil {
			return nil, 0, err
		}
	}

	// Compact any empty shards (defensive) while preserving deterministic ordering.
	assign, numShards = compactShards(assign, m)
	return assign, numShards, nil
}

func greedyModularityCommunities(
	ctx context.Context,
	m int,
	tok []int,
	adj [][]neighborEdge,
	deg []float64,
	twoM float64,
	targetShards int,
	commCap int,
) ([][]int, error) {
	members := make([][]int, m)
	commTok := make([]int, m)
	commVol := make([]float64, m)
	alive := make([]bool, m)
	commAdj := make([]map[int]float64, m)

	for i := 0; i < m; i++ {
		members[i] = []int{i}
		commTok[i] = tok[i]
		commVol[i] = deg[i]
		alive[i] = true
		commAdj[i] = make(map[int]float64, len(adj[i]))
		for _, ne := range adj[i] {
			commAdj[i][ne.to] = ne.w
		}
	}

	aliveCount := m
	if twoM > 0 {
		halfTwoM := twoM / 2.0
		twoMSq := twoM * twoM
		for aliveCount > targetShards {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			bestA, bestB := -1, -1
			bestDQ := 0.0

			for a := 0; a < m; a++ {
				if !alive[a] {
					continue
				}
				for b, wab := range commAdj[a] {
					if b <= a || !alive[b] {
						continue
					}
					if commTok[a]+commTok[b] > commCap {
						continue
					}
					dq := (wab / halfTwoM) - (commVol[a]*commVol[b])/twoMSq
					// Allow slightly non-negative merge when merging connected pairs strictly within cap
					// and still well above targetShards, preferring highest modularity gain.
					if dq > bestDQ || (dq == bestDQ && bestA >= 0 && (a < bestA || (a == bestA && b < bestB))) {
						bestDQ = dq
						bestA = a
						bestB = b
					}
				}
			}
			if bestA < 0 {
				break
			}
			// Merge bestB into bestA.
			members[bestA] = append(members[bestA], members[bestB]...)
			commTok[bestA] += commTok[bestB]
			commVol[bestA] += commVol[bestB]
			alive[bestB] = false
			aliveCount--

			delete(commAdj[bestA], bestB)
			for nb, w := range commAdj[bestB] {
				if nb == bestA || !alive[nb] {
					continue
				}
				commAdj[bestA][nb] += w
				commAdj[nb][bestA] += w
				delete(commAdj[nb], bestB)
			}
			commAdj[bestB] = nil
		}
	}

	out := make([][]int, 0, aliveCount)
	for i := 0; i < m; i++ {
		if alive[i] {
			sort.Ints(members[i])
			out = append(out, members[i])
		}
	}
	return out, nil
}

func packCommunitiesToShards(
	communities [][]int,
	m int,
	tok []int,
	adj [][]neighborEdge,
	numShards int,
	budgetTokens int,
	effectiveCap int,
	allowGrow bool,
) ([]int, int) {
	type commInfo struct {
		nodes  []int
		tokens int
		minID  int
	}
	infos := make([]commInfo, len(communities))
	for i, c := range communities {
		sum := 0
		for _, u := range c {
			sum += tok[u]
		}
		infos[i] = commInfo{nodes: c, tokens: sum, minID: c[0]}
	}
	sort.Slice(infos, func(i, j int) bool {
		if infos[i].tokens != infos[j].tokens {
			return infos[i].tokens > infos[j].tokens
		}
		if len(infos[i].nodes) != len(infos[j].nodes) {
			return len(infos[i].nodes) > len(infos[j].nodes)
		}
		return infos[i].minID < infos[j].minID
	})

	assign := make([]int, m)
	for i := range assign {
		assign[i] = -1
	}
	shardTok := make([]int, numShards)
	shardCount := make([]int, numShards)

	placeCommunity := func(ci commInfo, s int) {
		for _, u := range ci.nodes {
			assign[u] = s
			shardTok[s] += tok[u]
			shardCount[s]++
		}
	}

	// Seed each shard with one of the largest communities when available.
	seeded := 0
	for i := 0; i < len(infos) && seeded < numShards; i++ {
		placeCommunity(infos[i], seeded)
		seeded++
	}

	// Assign remaining communities by highest affinity to an existing shard within cap.
	for i := seeded; i < len(infos); i++ {
		ci := infos[i]
		aff := make([]float64, numShards)
		for _, u := range ci.nodes {
			for _, ne := range adj[u] {
				if ts := assign[ne.to]; ts >= 0 {
					aff[ts] += ne.w
				}
			}
		}

		bestS := -1
		bestAff := -1.0
		bestTok := math.MaxInt
		caps := []int{effectiveCap, budgetTokens}
		if !allowGrow {
			caps = append(caps, math.MaxInt)
		}
		for _, capLimit := range caps {
			for s := 0; s < numShards; s++ {
				if capLimit < math.MaxInt && shardTok[s]+ci.tokens > capLimit {
					continue
				}
				if bestS < 0 || aff[s] > bestAff || (aff[s] == bestAff && shardTok[s] < bestTok) {
					bestS = s
					bestAff = aff[s]
					bestTok = shardTok[s]
				}
			}
			if bestS >= 0 {
				break
			}
		}
		if bestS < 0 && allowGrow {
			bestS = numShards
			numShards++
			shardTok = append(shardTok, 0)
			shardCount = append(shardCount, 0)
		}
		if bestS < 0 {
			bestS = 0
		}
		placeCommunity(ci, bestS)
	}

	// If fewer communities existed than numShards, split the heaviest multi-node shard
	// by peeling off lowest-internal-affinity nodes until every shard is non-empty.
	for s := seeded; s < numShards; s++ {
		if shardCount[s] > 0 {
			continue
		}
		// Pick donor shard with > 1 nodes and largest token load.
		donor := -1
		for d := 0; d < numShards; d++ {
			if shardCount[d] <= 1 {
				continue
			}
			if donor < 0 || shardTok[d] > shardTok[donor] {
				donor = d
			}
		}
		if donor < 0 {
			break
		}
		// Pick node in donor with minimum internal edge weight to seed shard s.
		bestNode := -1
		bestInt := math.MaxFloat64
		for u := 0; u < m; u++ {
			if assign[u] != donor {
				continue
			}
			iw := 0.0
			for _, ne := range adj[u] {
				if assign[ne.to] == donor {
					iw += ne.w
				}
			}
			if bestNode < 0 || iw < bestInt {
				bestNode = u
				bestInt = iw
			}
		}
		if bestNode >= 0 {
			assign[bestNode] = s
			shardTok[donor] -= tok[bestNode]
			shardCount[donor]--
			shardTok[s] += tok[bestNode]
			shardCount[s]++
		}
	}

	return assign, numShards
}

func refinePartitionFM(
	ctx context.Context,
	assign []int,
	m int,
	tok []int,
	adj [][]neighborEdge,
	numShards int,
	budgetTokens int,
	effectiveCap int,
) error {
	const maxPasses = 20
	const eps = 1e-9

	shardTok := make([]int, numShards)
	shardCount := make([]int, numShards)
	for u := 0; u < m; u++ {
		s := assign[u]
		shardTok[s] += tok[u]
		shardCount[s]++
	}

	computeCut := func(a []int) float64 {
		cut := 0.0
		for u := 0; u < m; u++ {
			for _, ne := range adj[u] {
				if ne.to > u && a[u] != a[ne.to] {
					cut += ne.w
				}
			}
		}
		return cut
	}

	canMove := func(u, from, to int) bool {
		if shardCount[from] <= 1 {
			return false
		}
		newTo := shardTok[to] + tok[u]
		if newTo <= effectiveCap {
			return true
		}
		// Always allow moves that strictly reduce a budgetTokens violation.
		if shardTok[from] > budgetTokens && newTo < shardTok[from] {
			return true
		}
		return false
	}

	for pass := 0; pass < maxPasses; pass++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		improved := false

		// FM single-node pass with move rollback to best prefix state.
		startCut := computeCut(assign)
		bestCut := startCut
		bestAssign := append([]int(nil), assign...)

		locked := make([]bool, m)
		curCut := startCut

		for step := 0; step < m; step++ {
			if err := ctx.Err(); err != nil {
				return err
			}
			bestU, bestT := -1, -1
			bestGain := -math.MaxFloat64

			for u := 0; u < m; u++ {
				if locked[u] {
					continue
				}
				from := assign[u]
				if shardCount[from] <= 1 {
					continue
				}
				ext := make([]float64, numShards)
				for _, ne := range adj[u] {
					ext[assign[ne.to]] += ne.w
				}
				intW := ext[from]
				for t := 0; t < numShards; t++ {
					if t == from || !canMove(u, from, t) {
						continue
					}
					gain := ext[t] - intW
					if gain > bestGain+eps {
						bestGain = gain
						bestU = u
						bestT = t
					}
				}
			}
			if bestU < 0 {
				break
			}
			// Stop exploring deeply negative trajectories once cut degrades significantly.
			if bestGain < -1e-9 && step > m/2 {
				break
			}
			from := assign[bestU]
			assign[bestU] = bestT
			shardTok[from] -= tok[bestU]
			shardCount[from]--
			shardTok[bestT] += tok[bestU]
			shardCount[bestT]++
			locked[bestU] = true
			curCut -= bestGain

			if curCut < bestCut-eps {
				bestCut = curCut
				copy(bestAssign, assign)
			}
		}

		// Restore best prefix state from FM pass.
		copy(assign, bestAssign)
		for s := 0; s < numShards; s++ {
			shardTok[s] = 0
			shardCount[s] = 0
		}
		for u := 0; u < m; u++ {
			s := assign[u]
			shardTok[s] += tok[u]
			shardCount[s]++
		}
		if bestCut < startCut-eps {
			improved = true
		}

		// Kernighan-Lin pairwise swap pass restricted to boundary nodes (nodes with
		// cross-shard edges) and capped on large graphs so runtime stays strictly bounded.
		for swaps := 0; swaps < klMaxSwapsPerPass; swaps++ {
			if err := ctx.Err(); err != nil {
				return err
			}
			boundary := selectBoundaryNodes(m, assign, adj, klBoundaryCap)
			if len(boundary) < 2 {
				break
			}
			bestU, bestV := -1, -1
			bestSwapGain := eps
			for bi := 0; bi < len(boundary); bi++ {
				u := boundary[bi]
				su := assign[u]
				for bj := bi + 1; bj < len(boundary); bj++ {
					v := boundary[bj]
					sv := assign[v]
					if su == sv {
						continue
					}
					newSuTok := shardTok[su] - tok[u] + tok[v]
					newSvTok := shardTok[sv] - tok[v] + tok[u]
					if (newSuTok > effectiveCap && newSuTok > shardTok[su]) ||
						(newSvTok > effectiveCap && newSvTok > shardTok[sv]) {
						continue
					}
					if (newSuTok > budgetTokens && newSuTok > shardTok[su]) ||
						(newSvTok > budgetTokens && newSvTok > shardTok[sv]) {
						continue
					}
					var uToSv, uToSu, vToSu, vToSv, wuv float64
					for _, ne := range adj[u] {
						if ne.to == v {
							wuv = ne.w
						}
						if assign[ne.to] == sv {
							uToSv += ne.w
						} else if assign[ne.to] == su {
							uToSu += ne.w
						}
					}
					for _, ne := range adj[v] {
						if assign[ne.to] == su {
							vToSu += ne.w
						} else if assign[ne.to] == sv {
							vToSv += ne.w
						}
					}
					swapGain := (uToSv - uToSu) + (vToSu - vToSv) - 2*wuv
					if swapGain > bestSwapGain {
						bestSwapGain = swapGain
						bestU = u
						bestV = v
					}
				}
			}
			if bestU < 0 {
				break
			}
			su, sv := assign[bestU], assign[bestV]
			assign[bestU] = sv
			assign[bestV] = su
			shardTok[su] = shardTok[su] - tok[bestU] + tok[bestV]
			shardTok[sv] = shardTok[sv] - tok[bestV] + tok[bestU]
			improved = true
		}

		if !improved {
			break
		}
	}
	return nil
}

// selectBoundaryNodes returns sorted local node indices that have at least one
// cross-shard neighbor, capped to the top maxNodes by external cut weight.
func selectBoundaryNodes(m int, assign []int, adj [][]neighborEdge, maxNodes int) []int {
	type bnode struct {
		id   int
		extW float64
	}
	var cands []bnode
	for u := 0; u < m; u++ {
		su := assign[u]
		var extW float64
		for _, ne := range adj[u] {
			if assign[ne.to] != su {
				extW += ne.w
			}
		}
		if extW > 0 {
			cands = append(cands, bnode{id: u, extW: extW})
		}
	}
	if maxNodes > 0 && len(cands) > maxNodes {
		sort.Slice(cands, func(i, j int) bool {
			if cands[i].extW != cands[j].extW {
				return cands[i].extW > cands[j].extW
			}
			return cands[i].id < cands[j].id
		})
		cands = cands[:maxNodes]
	}
	out := make([]int, len(cands))
	for i, c := range cands {
		out[i] = c.id
	}
	sort.Ints(out)
	return out
}

func compactShards(assign []int, m int) ([]int, int) {
	remap := make(map[int]int)
	next := 0
	for u := 0; u < m; u++ {
		old := assign[u]
		id, ok := remap[old]
		if !ok {
			id = next
			remap[old] = id
			next++
		}
		assign[u] = id
	}
	return assign, next
}

func buildWorkShards(
	nodes []decomposeNode,
	implIndices []int,
	shardOfNode []int,
	numShards int,
	edges map[edgePair]*edgeAccum,
	isContract []bool,
) []WorkShard {
	shards := make([]WorkShard, numShards)
	fileSets := make([]map[string]struct{}, numShards)
	contractDepSets := make([]map[string]struct{}, numShards)
	for s := 0; s < numShards; s++ {
		fileSets[s] = make(map[string]struct{})
		contractDepSets[s] = make(map[string]struct{})
	}

	for _, g := range implIndices {
		s := shardOfNode[g]
		if s < 0 || s >= numShards {
			continue
		}
		ch := nodes[g].chunk
		shards[s].Chunks = append(shards[s].Chunks, ch)
		shards[s].EstimatedTokens += ch.Tokens
		fileSets[s][ch.File] = struct{}{}
	}

	for _, pair := range sortedEdgePairs(edges) {
		acc := edges[pair]
		w := acc.total()
		if w <= 0 {
			continue
		}
		su, sv := shardOfNode[pair.u], shardOfNode[pair.v]
		switch {
		case su >= 0 && sv >= 0 && su == sv:
			shards[su].InternalWeight += w
		case su >= 0 && sv >= 0 && su != sv:
			ce := CouplingEdge{
				From:            nodes[pair.u].chunk.ID,
				To:              nodes[pair.v].chunk.ID,
				Weight:          roundWeight(w),
				SyntacticWeight: roundWeight(acc.synWeight),
				SemanticWeight:  roundWeight(acc.semWeight),
				TemporalWeight:  roundWeight(acc.tempWeight),
				SemanticCosine:  acc.semCosine,
				CoChangeCount:   acc.coChangeCount,
			}
			shards[su].CrossShardWeight += w
			shards[su].CrossShardEdges = append(shards[su].CrossShardEdges, ce)
			shards[sv].CrossShardWeight += w
			shards[sv].CrossShardEdges = append(shards[sv].CrossShardEdges, ce)
		case su >= 0 && isContract[pair.v]:
			contractDepSets[su][nodes[pair.v].chunk.ID] = struct{}{}
		case sv >= 0 && isContract[pair.u]:
			contractDepSets[sv][nodes[pair.u].chunk.ID] = struct{}{}
		}
	}

	for s := 0; s < numShards; s++ {
		sort.Slice(shards[s].Chunks, func(i, j int) bool {
			return shards[s].Chunks[i].ID < shards[s].Chunks[j].ID
		})
		for f := range fileSets[s] {
			shards[s].Files = append(shards[s].Files, f)
		}
		sort.Strings(shards[s].Files)
		for dep := range contractDepSets[s] {
			shards[s].ContractDeps = append(shards[s].ContractDeps, dep)
		}
		sort.Strings(shards[s].ContractDeps)
		sort.Slice(shards[s].CrossShardEdges, func(i, j int) bool {
			if shards[s].CrossShardEdges[i].Weight != shards[s].CrossShardEdges[j].Weight {
				return shards[s].CrossShardEdges[i].Weight > shards[s].CrossShardEdges[j].Weight
			}
			if shards[s].CrossShardEdges[i].From != shards[s].CrossShardEdges[j].From {
				return shards[s].CrossShardEdges[i].From < shards[s].CrossShardEdges[j].From
			}
			return shards[s].CrossShardEdges[i].To < shards[s].CrossShardEdges[j].To
		})
		shards[s].InternalWeight = roundWeight(shards[s].InternalWeight)
		shards[s].CrossShardWeight = roundWeight(shards[s].CrossShardWeight)
	}

	// Deterministic shard order by earliest canonical chunk ID.
	sort.Slice(shards, func(i, j int) bool {
		if len(shards[i].Chunks) == 0 || len(shards[j].Chunks) == 0 {
			return len(shards[i].Chunks) > len(shards[j].Chunks)
		}
		return shards[i].Chunks[0].ID < shards[j].Chunks[0].ID
	})
	for i := range shards {
		shards[i].Index = i
		shards[i].ID = fmt.Sprintf("shard-%d", i+1)
	}
	return shards
}

func canonicalPair(u, v int) edgePair {
	if u > v {
		u, v = v, u
	}
	return edgePair{u: u, v: v}
}

func getOrCreateEdge(edges map[edgePair]*edgeAccum, u, v int) *edgeAccum {
	p := canonicalPair(u, v)
	acc, ok := edges[p]
	if !ok {
		acc = &edgeAccum{}
		edges[p] = acc
	}
	return acc
}

func sortedEdgePairs(edges map[edgePair]*edgeAccum) []edgePair {
	pairs := make([]edgePair, 0, len(edges))
	for p := range edges {
		pairs = append(pairs, p)
	}
	sort.Slice(pairs, func(i, j int) bool {
		if pairs[i].u != pairs[j].u {
			return pairs[i].u < pairs[j].u
		}
		return pairs[i].v < pairs[j].v
	})
	return pairs
}

func roundWeight(w float64) float64 {
	return math.Round(w*1000) / 1000
}
