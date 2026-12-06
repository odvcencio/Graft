package coord

import (
	"context"
	"fmt"
	"sort"
	"strings"
)

const (
	defaultDecomposedPlanTitle = "Decomposed chunk plan"
	contractPhaseStepID        = "contract-phase"
	contractTaskPriority       = 100
	shardTaskPriority          = 50

	tagPrefixDependsOn = "depends-on:"
	tagPrefixFile      = "file:"
	tagPrefixEntity    = "entity:"
)

// MaterializedDecomposition summarizes the persisted Plan and Tasks created
// from a two-phase DecompositionPlan.
type MaterializedDecomposition struct {
	PlanID         string                    `json:"plan_id"`
	Title          string                    `json:"title"`
	ContractTaskID string                    `json:"contract_task_id,omitempty"`
	ShardTaskIDs   []string                  `json:"shard_task_ids"`
	Tasks          []MaterializedTaskSummary `json:"tasks"`
}

// MaterializedTaskSummary describes one persisted Task created during
// decomposition plan materialization.
type MaterializedTaskSummary struct {
	TaskID          string   `json:"task_id"`
	PlanStepID      string   `json:"plan_step_id,omitempty"`
	Phase           string   `json:"phase"`
	ShardID         string   `json:"shard_id,omitempty"`
	Title           string   `json:"title"`
	Status          string   `json:"status"`
	DependsOn       []string `json:"depends_on,omitempty"`
	Files           []string `json:"files,omitempty"`
	EntityKeys      []string `json:"entity_keys,omitempty"`
	ChunkIDs        []string `json:"chunk_ids,omitempty"`
	ContractDeps    []string `json:"contract_deps,omitempty"`
	EstimatedTokens int      `json:"estimated_tokens"`
}

// TaskDependsOn returns the deduplicated, sorted task IDs declared via
// "depends-on:<task-id>" tags on a Task.
func TaskDependsOn(task *Task) []string {
	return extractTaskTagValues(task, tagPrefixDependsOn)
}

// TaskScopedFiles returns the deduplicated, sorted repo-relative file paths
// declared via "file:<path>" tags on a Task.
func TaskScopedFiles(task *Task) []string {
	return extractTaskTagValues(task, tagPrefixFile)
}

// TaskScopedEntities returns the deduplicated, sorted entity keys declared via
// "entity:<key>" tags on a Task.
func TaskScopedEntities(task *Task) []string {
	return extractTaskTagValues(task, tagPrefixEntity)
}

func extractTaskTagValues(task *Task, prefix string) []string {
	if task == nil || len(task.Tags) == 0 {
		return nil
	}
	seen := make(map[string]struct{})
	var out []string
	for _, tag := range task.Tags {
		if !strings.HasPrefix(tag, prefix) {
			continue
		}
		val := strings.TrimPrefix(tag, prefix)
		if val == "" {
			continue
		}
		if _, ok := seen[val]; ok {
			continue
		}
		seen[val] = struct{}{}
		out = append(out, val)
	}
	sort.Strings(out)
	return out
}

// MaterializeDecompositionPlan persists a two-phase DecompositionPlan into
// Graft's coordination ledger as a Plan plus ordered Phase-1 (contract) and
// Phase-2 (parallel work shard) Tasks.
//
// Phase 1 creates a high-priority contract-phase task when plan.ContractPhase
// is non-empty. Phase 2 creates one task per WorkShard scoped to that shard's
// exact files and entity keys; whenever a Phase-1 contract task was created,
// each shard task declares a dependency on it ("depends-on:<contractTaskID>")
// and starts in "blocked" status so workers land contracts before fanning out.
func (c *Coordinator) MaterializeDecompositionPlan(ctx context.Context, title string, plan *DecompositionPlan) (_ *MaterializedDecomposition, retErr error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if c == nil || c.Repo == nil {
		return nil, fmt.Errorf("materialize decomposition plan: coordinator repository is nil")
	}
	if plan == nil {
		return nil, fmt.Errorf("materialize decomposition plan: decomposition plan is nil")
	}

	var (
		createdPlanID  string
		createdTaskIDs []string
	)
	defer func() {
		if retErr == nil {
			return
		}
		for i := len(createdTaskIDs) - 1; i >= 0; i-- {
			_ = c.DeleteTask(createdTaskIDs[i])
		}
		if createdPlanID != "" {
			_ = c.DeletePlan(createdPlanID)
		}
	}()

	planTitle := strings.TrimSpace(title)
	if planTitle == "" {
		planTitle = defaultDecomposedPlanTitle
	}

	contractCount := plan.ContractCount
	if contractCount == 0 && len(plan.ContractPhase) > 0 {
		contractCount = len(plan.ContractPhase)
	}
	shardCount := plan.ShardCount
	if shardCount == 0 && len(plan.Shards) > 0 {
		shardCount = len(plan.Shards)
	}
	totalChunks := plan.TotalChunks
	if totalChunks == 0 {
		totalChunks = len(plan.ContractPhase)
		for _, sh := range plan.Shards {
			totalChunks += len(sh.Chunks)
		}
	}

	contractFiles, contractEntityKeys, contractChunkIDs, contractTokens := collectChunkScope(plan.ContractPhase, nil)

	steps := make([]PlanStep, 0, len(plan.Shards)+1)
	if len(plan.ContractPhase) > 0 {
		steps = append(steps, PlanStep{
			ID: contractPhaseStepID,
			Description: fmt.Sprintf("Phase 1 (contracts): Land %d contract chunk(s) across %d file(s) (~%d tokens)",
				len(plan.ContractPhase), len(contractFiles), contractTokens),
			Status: "pending",
		})
	}
	for i, sh := range plan.Shards {
		shardID := normalizedShardID(sh, i)
		shardFiles, _, _, shardTokens := collectChunkScope(sh.Chunks, sh.Files)
		if sh.EstimatedTokens > 0 {
			shardTokens = sh.EstimatedTokens
		}
		steps = append(steps, PlanStep{
			ID: shardID,
			Description: fmt.Sprintf("Phase 2 (%s): Implement %d chunk(s) across %d file(s) (~%d tokens)",
				shardID, len(sh.Chunks), len(shardFiles), shardTokens),
			Status: "pending",
		})
	}

	coordPlan := &Plan{
		Title:       planTitle,
		Description: formatMaterializedPlanDescription(plan, totalChunks, contractCount, shardCount),
		Status:      "active",
		Steps:       steps,
	}
	if err := c.CreatePlan(coordPlan); err != nil {
		return nil, fmt.Errorf("materialize decomposition plan: create plan: %w", err)
	}
	createdPlanID = coordPlan.ID

	res := &MaterializedDecomposition{
		PlanID:       coordPlan.ID,
		Title:        coordPlan.Title,
		ShardTaskIDs: make([]string, 0, len(plan.Shards)),
		Tasks:        make([]MaterializedTaskSummary, 0, len(plan.Shards)+1),
	}

	// Phase 1: Contracts task.
	if len(plan.ContractPhase) > 0 {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		contractTask := &Task{
			Title:       fmt.Sprintf("%s — Phase 1: Contract Chunks (%d chunks)", planTitle, len(plan.ContractPhase)),
			Description: formatContractTaskDescription(plan.ContractPhase, contractFiles, contractTokens),
			Status:      "pending",
			PlanID:      coordPlan.ID,
			PlanStepID:  contractPhaseStepID,
			Priority:    contractTaskPriority,
			Tags:        buildContractTaskTags(contractFiles, contractEntityKeys),
		}
		if err := c.CreateTask(contractTask); err != nil {
			return nil, fmt.Errorf("materialize decomposition plan: create contract task: %w", err)
		}
		createdTaskIDs = append(createdTaskIDs, contractTask.ID)
		res.ContractTaskID = contractTask.ID
		res.Tasks = append(res.Tasks, MaterializedTaskSummary{
			TaskID:          contractTask.ID,
			PlanStepID:      contractPhaseStepID,
			Phase:           "contracts",
			ShardID:         contractPhaseStepID,
			Title:           contractTask.Title,
			Status:          contractTask.Status,
			Files:           contractFiles,
			EntityKeys:      contractEntityKeys,
			ChunkIDs:        contractChunkIDs,
			EstimatedTokens: contractTokens,
		})
	}

	// Phase 2: Parallel WorkShard tasks.
	for i, sh := range plan.Shards {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		shardID := normalizedShardID(sh, i)
		shardFiles, shardEntityKeys, shardChunkIDs, shardTokens := collectChunkScope(sh.Chunks, sh.Files)
		if sh.EstimatedTokens > 0 {
			shardTokens = sh.EstimatedTokens
		}

		var dependsOn []string
		taskStatus := "pending"
		if res.ContractTaskID != "" {
			dependsOn = []string{res.ContractTaskID}
			taskStatus = "blocked"
		}

		contractDeps := sortedUniqueStrings(sh.ContractDeps)

		shardTask := &Task{
			Title:       fmt.Sprintf("%s — Phase 2: %s (%d chunks, %d files)", planTitle, shardID, len(sh.Chunks), len(shardFiles)),
			Description: formatShardTaskDescription(shardID, sh, shardFiles, shardTokens, plan.BudgetTokens, res.ContractTaskID, contractDeps),
			Status:      taskStatus,
			PlanID:      coordPlan.ID,
			PlanStepID:  shardID,
			Priority:    shardTaskPriority,
			Tags:        buildShardTaskTags(shardID, res.ContractTaskID, shardFiles, shardEntityKeys),
		}
		if err := c.CreateTask(shardTask); err != nil {
			return nil, fmt.Errorf("materialize decomposition plan: create shard task %s: %w", shardID, err)
		}
		createdTaskIDs = append(createdTaskIDs, shardTask.ID)
		res.ShardTaskIDs = append(res.ShardTaskIDs, shardTask.ID)
		res.Tasks = append(res.Tasks, MaterializedTaskSummary{
			TaskID:          shardTask.ID,
			PlanStepID:      shardID,
			Phase:           "shard",
			ShardID:         shardID,
			Title:           shardTask.Title,
			Status:          shardTask.Status,
			DependsOn:       dependsOn,
			Files:           shardFiles,
			EntityKeys:      shardEntityKeys,
			ChunkIDs:        shardChunkIDs,
			ContractDeps:    contractDeps,
			EstimatedTokens: shardTokens,
		})
	}

	return res, nil
}

func normalizedShardID(sh WorkShard, idx int) string {
	if id := strings.TrimSpace(sh.ID); id != "" {
		return id
	}
	return fmt.Sprintf("shard-%d", idx+1)
}

func collectChunkScope(chunks []ShardChunk, extraFiles []string) (files, entityKeys, chunkIDs []string, tokens int) {
	fileSet := make(map[string]struct{}, len(extraFiles)+len(chunks))
	entitySet := make(map[string]struct{}, len(chunks))
	chunkIDSet := make(map[string]struct{}, len(chunks))

	for _, f := range extraFiles {
		if f = strings.TrimSpace(f); f != "" {
			fileSet[f] = struct{}{}
		}
	}
	for _, ch := range chunks {
		tokens += ch.Tokens
		if f := strings.TrimSpace(ch.File); f != "" {
			fileSet[f] = struct{}{}
		}
		key := strings.TrimSpace(ch.Key)
		if key == "" {
			key = strings.TrimSpace(ch.ID)
		}
		if key != "" {
			entitySet[key] = struct{}{}
		}
		cid := strings.TrimSpace(ch.ID)
		if cid == "" && ch.File != "" && ch.Name != "" {
			cid = ch.File + "::" + ch.Name
		}
		if cid != "" {
			chunkIDSet[cid] = struct{}{}
		}
	}

	return sortedMapKeys(fileSet), sortedMapKeys(entitySet), sortedMapKeys(chunkIDSet), tokens
}

func sortedMapKeys(m map[string]struct{}) []string {
	if len(m) == 0 {
		return nil
	}
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func sortedUniqueStrings(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(in))
	for _, s := range in {
		if s = strings.TrimSpace(s); s != "" {
			seen[s] = struct{}{}
		}
	}
	return sortedMapKeys(seen)
}

func formatMaterializedPlanDescription(plan *DecompositionPlan, totalChunks, contractCount, shardCount int) string {
	implCount := totalChunks - contractCount
	if implCount < 0 {
		implCount = 0
	}
	var b strings.Builder
	b.WriteString("Contract-first two-phase codebase decomposition plan.\n")
	if plan.PathPrefix != "" {
		fmt.Fprintf(&b, "Path: %s\n", plan.PathPrefix)
	}
	fmt.Fprintf(&b, "Summary: total_chunks=%d contracts=%d implementation=%d shards=%d isolation=%.1f%%",
		totalChunks, contractCount, implCount, shardCount, plan.IsolationRatio*100)
	if plan.BudgetTokens > 0 {
		fmt.Fprintf(&b, " budget_tokens=%d", plan.BudgetTokens)
	}
	b.WriteString("\n")
	fmt.Fprintf(&b, "Coupling: total_weight=%.2f cross_shard_cut=%.2f",
		plan.TotalEdgeWeight, plan.CrossShardCutWeight)
	return b.String()
}

func formatContractTaskDescription(chunks []ShardChunk, files []string, estimatedTokens int) string {
	var b strings.Builder
	b.WriteString("Phase 1 (Contract-First): Land shared interface/type contract declarations before parallel Phase-2 shards.\n")
	fmt.Fprintf(&b, "Estimated-Tokens: %d\n", estimatedTokens)
	if len(files) > 0 {
		b.WriteString("Files:\n")
		for _, f := range files {
			fmt.Fprintf(&b, "  - %s\n", f)
		}
	}
	if len(chunks) > 0 {
		b.WriteString("Entities:\n")
		for _, ch := range chunks {
			key := ch.Key
			if key == "" {
				key = ch.ID
			}
			fmt.Fprintf(&b, "  - %s [key=%s] (%d tok", ch.ID, key, ch.Tokens)
			if ch.ContractScore > 0 {
				fmt.Fprintf(&b, ", fan-in=%d", ch.ContractScore)
			}
			if ch.Reason != "" {
				fmt.Fprintf(&b, ", %s", ch.Reason)
			}
			b.WriteString(")\n")
		}
	}
	return strings.TrimRight(b.String(), "\n")
}

func formatShardTaskDescription(shardID string, sh WorkShard, files []string, estimatedTokens, budgetTokens int, contractTaskID string, contractDeps []string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Phase 2 (Parallel Work Shard %s): Implement scoped declarations independently.\n", shardID)
	if contractTaskID != "" {
		fmt.Fprintf(&b, "Depends-On: %s\n", contractTaskID)
	}
	if budgetTokens > 0 {
		fmt.Fprintf(&b, "Estimated-Tokens: %d / %d\n", estimatedTokens, budgetTokens)
	} else {
		fmt.Fprintf(&b, "Estimated-Tokens: %d\n", estimatedTokens)
	}
	if len(contractDeps) > 0 {
		fmt.Fprintf(&b, "Contract-Deps: %s\n", strings.Join(contractDeps, ", "))
	}
	if len(files) > 0 {
		b.WriteString("Files:\n")
		for _, f := range files {
			fmt.Fprintf(&b, "  - %s\n", f)
		}
	}
	if len(sh.Chunks) > 0 {
		b.WriteString("Entities:\n")
		for _, ch := range sh.Chunks {
			key := ch.Key
			if key == "" {
				key = ch.ID
			}
			fmt.Fprintf(&b, "  - %s [key=%s] (%d tok)\n", ch.ID, key, ch.Tokens)
		}
	}
	return strings.TrimRight(b.String(), "\n")
}

func buildContractTaskTags(files, entityKeys []string) []string {
	tags := make([]string, 0, 3+len(files)+len(entityKeys))
	tags = append(tags, "decompose", "phase:1", contractPhaseStepID)
	for _, f := range files {
		tags = append(tags, tagPrefixFile+f)
	}
	for _, k := range entityKeys {
		tags = append(tags, tagPrefixEntity+k)
	}
	return tags
}

func buildShardTaskTags(shardID, contractTaskID string, files, entityKeys []string) []string {
	tags := make([]string, 0, 4+len(files)+len(entityKeys))
	tags = append(tags, "decompose", "phase:2", "shard:"+shardID)
	if contractTaskID != "" {
		tags = append(tags, tagPrefixDependsOn+contractTaskID)
	}
	for _, f := range files {
		tags = append(tags, tagPrefixFile+f)
	}
	for _, k := range entityKeys {
		tags = append(tags, tagPrefixEntity+k)
	}
	return tags
}
