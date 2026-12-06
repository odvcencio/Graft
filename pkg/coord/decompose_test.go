package coord

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func writeAndCommitFiles(t *testing.T, c *Coordinator, files map[string]string, message string) {
	t.Helper()
	var paths []string
	for rel, content := range files {
		abs := filepath.Join(c.Repo.RootDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", rel, err)
		}
		if err := os.WriteFile(abs, []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
		paths = append(paths, rel)
	}
	if err := c.Repo.Add(paths); err != nil {
		t.Fatalf("Add(%v): %v", paths, err)
	}
	if _, err := c.Repo.Commit(message, "Tester <test@example.com>"); err != nil {
		t.Fatalf("Commit(%q): %v", message, err)
	}
}

func shardIndexBySymbol(plan *DecompositionPlan, fileSuffix, symbolName string) int {
	for _, sh := range plan.Shards {
		for _, ch := range sh.Chunks {
			if strings.HasSuffix(ch.File, fileSuffix) && ch.Name == symbolName {
				return sh.Index
			}
		}
	}
	return -1
}

func hasContractSymbol(plan *DecompositionPlan, fileSuffix, symbolName string) bool {
	for _, ch := range plan.ContractPhase {
		if strings.HasSuffix(ch.File, fileSuffix) && ch.Name == symbolName {
			return true
		}
	}
	return false
}

func TestDecomposeMultiLanguageContractsAndShards(t *testing.T) {
	c := newTestCoordinator(t)

	writeAndCommitFiles(t, c, map[string]string{
		"go.mod": "module example.com/shop\n\ngo 1.24\n",
		"pkg/contracts/store.go": `package contracts

type Store interface {
	SaveOrder(o Order) error
	LoadOrder(id string) (Order, error)
}

type Order struct {
	ID     string
	Amount int
}
`,
		"pkg/orders/validator.go": `package orders

import "example.com/shop/pkg/contracts"

func ValidateOrderPayload(o contracts.Order) error {
	if o.ID == "" || o.Amount <= 0 {
		return nil
	}
	return nil
}

func NormalizeOrderID(id string) string {
	return id
}
`,
		"pkg/orders/service.go": `package orders

import "example.com/shop/pkg/contracts"

func CreateOrder(store contracts.Store, o contracts.Order) error {
	o.ID = NormalizeOrderID(o.ID)
	if err := ValidateOrderPayload(o); err != nil {
		return err
	}
	return store.SaveOrder(o)
}

func FetchOrder(store contracts.Store, id string) (contracts.Order, error) {
	id = NormalizeOrderID(id)
	return store.LoadOrder(id)
}
`,
		"pkg/billing/ledger.go": `package billing

import "example.com/shop/pkg/contracts"

func ComputeTaxCents(o contracts.Order) int {
	return o.Amount / 10
}

func RecordLedgerEntry(store contracts.Store, o contracts.Order) error {
	o.Amount += ComputeTaxCents(o)
	return store.SaveOrder(o)
}
`,
		"pkg/billing/engine.go": `package billing

import "example.com/shop/pkg/contracts"

func ChargeOrder(store contracts.Store, o contracts.Order) error {
	tax := ComputeTaxCents(o)
	o.Amount += tax
	return RecordLedgerEntry(store, o)
}

func RefundOrder(store contracts.Store, id string) error {
	ord, err := store.LoadOrder(id)
	if err != nil {
		return err
	}
	ord.Amount = -ord.Amount
	return RecordLedgerEntry(store, ord)
}
`,
		"py/analytics/metrics.py": `def compute_retention_rate(active, total):
    if total == 0:
        return 0.0
    return active / total

def compute_churn_rate(active, total):
    return 1.0 - compute_retention_rate(active, total)
`,
		"py/analytics/report.py": `from metrics import compute_retention_rate, compute_churn_rate

def build_analytics_report(active, total):
    ret = compute_retention_rate(active, total)
    churn = compute_churn_rate(active, total)
    return {"retention": ret, "churn": churn}
`,
		"web/contracts.ts": `export interface InvoiceDTO {
  id: string;
  totalCents: number;
}
`,
		"web/invoice_ui.ts": `import { InvoiceDTO } from "./contracts";

export function formatInvoiceSummary(inv: InvoiceDTO): string {
  return inv.id + ":" + String(inv.totalCents);
}

export function renderInvoiceBanner(inv: InvoiceDTO): string {
  return "[" + formatInvoiceSummary(inv) + "]";
}
`,
	}, "initial multi-language shop")

	plan, err := c.Decompose(context.Background(), DecomposeOptions{
		NumShards: 4,
	})
	if err != nil {
		t.Fatalf("Decompose: %v", err)
	}

	// Verify contracts are isolated in Phase 1.
	if !hasContractSymbol(plan, "pkg/contracts/store.go", "Store") {
		t.Errorf("expected Go Store interface in ContractPhase, got %+v", plan.ContractPhase)
	}
	if !hasContractSymbol(plan, "pkg/contracts/store.go", "Order") {
		t.Errorf("expected Go Order struct in ContractPhase, got %+v", plan.ContractPhase)
	}
	if !hasContractSymbol(plan, "web/contracts.ts", "InvoiceDTO") {
		t.Errorf("expected TS InvoiceDTO interface in ContractPhase, got %+v", plan.ContractPhase)
	}

	// Verify accounting invariants.
	implCount := 0
	for _, sh := range plan.Shards {
		implCount += len(sh.Chunks)
	}
	if plan.ContractCount != len(plan.ContractPhase) {
		t.Errorf("ContractCount=%d != len(ContractPhase)=%d", plan.ContractCount, len(plan.ContractPhase))
	}
	if plan.ShardCount != len(plan.Shards) {
		t.Errorf("ShardCount=%d != len(Shards)=%d", plan.ShardCount, len(plan.Shards))
	}
	if plan.TotalChunks != plan.ContractCount+implCount {
		t.Errorf("TotalChunks=%d != ContractCount(%d)+implCount(%d)", plan.TotalChunks, plan.ContractCount, implCount)
	}

	// Verify tightly-coupled pairs land in the same shard.
	ordersCreate := shardIndexBySymbol(plan, "pkg/orders/service.go", "CreateOrder")
	ordersNorm := shardIndexBySymbol(plan, "pkg/orders/validator.go", "NormalizeOrderID")
	if ordersCreate < 0 || ordersCreate != ordersNorm {
		t.Errorf("expected CreateOrder (%d) and NormalizeOrderID (%d) in same shard", ordersCreate, ordersNorm)
	}

	billingCharge := shardIndexBySymbol(plan, "pkg/billing/engine.go", "ChargeOrder")
	billingLedger := shardIndexBySymbol(plan, "pkg/billing/ledger.go", "RecordLedgerEntry")
	if billingCharge < 0 || billingCharge != billingLedger {
		t.Errorf("expected ChargeOrder (%d) and RecordLedgerEntry (%d) in same shard", billingCharge, billingLedger)
	}

	pyMetrics := shardIndexBySymbol(plan, "py/analytics/metrics.py", "compute_retention_rate")
	pyReport := shardIndexBySymbol(plan, "py/analytics/report.py", "build_analytics_report")
	if pyMetrics < 0 || pyMetrics != pyReport {
		t.Errorf("expected compute_retention_rate (%d) and build_analytics_report (%d) in same shard", pyMetrics, pyReport)
	}

	tsFormat := shardIndexBySymbol(plan, "web/invoice_ui.ts", "formatInvoiceSummary")
	tsRender := shardIndexBySymbol(plan, "web/invoice_ui.ts", "renderInvoiceBanner")
	if tsFormat < 0 || tsFormat != tsRender {
		t.Errorf("expected formatInvoiceSummary (%d) and renderInvoiceBanner (%d) in same shard", tsFormat, tsRender)
	}

	if plan.IsolationRatio <= 0.5 {
		t.Errorf("expected IsolationRatio > 0.5, got %.4f (total=%.3f cut=%.3f)",
			plan.IsolationRatio, plan.TotalEdgeWeight, plan.CrossShardCutWeight)
	}

	// Verify determinism across runs.
	plan2, err := c.Decompose(context.Background(), DecomposeOptions{NumShards: 4})
	if err != nil {
		t.Fatalf("second Decompose: %v", err)
	}
	if !reflect.DeepEqual(plan, plan2) {
		t.Errorf("Decompose output is not deterministic across repeated invocations")
	}
}

func TestDecomposeTemporalCoChangePullsDisconnectedChunks(t *testing.T) {
	c := newTestCoordinator(t)

	// Four syntactically disconnected, lexically unrelated chunks across Go and Python.
	writeAndCommitFiles(t, c, map[string]string{
		"go.mod": "module example.com/temporal\n\ngo 1.24\n",
		"svc/alpha.go": `package svc

func LaunchTelemetryProbe(seed int) int {
	return seed + 1
}
`,
		"ops/beta.py": `def render_dashboard_banner(title):
    return f"banner:{title}:v1"
`,
		"svc/gamma.go": `package svc

func CompressArchiveStream(raw string) string {
	return raw + ":v1"
}
`,
		"ops/delta.py": `def prune_orphan_snapshots(limit):
    return limit - 1
`,
	}, "initial commit")

	// Repeatedly co-change (alpha, beta) together and (gamma, delta) together.
	for i, suffix := range []string{"v2", "v3", "v4"} {
		writeAndCommitFiles(t, c, map[string]string{
			"svc/alpha.go": "package svc\n\nfunc LaunchTelemetryProbe(seed int) int {\n\treturn seed + " + string(rune('2'+i)) + "\n}\n",
			"ops/beta.py":  "def render_dashboard_banner(title):\n    return f\"banner:{title}:" + suffix + "\"\n",
		}, "cochange alpha+beta "+suffix)

		writeAndCommitFiles(t, c, map[string]string{
			"svc/gamma.go": "package svc\n\nfunc CompressArchiveStream(raw string) string {\n\treturn raw + \":" + suffix + "\"\n}\n",
			"ops/delta.py": "def prune_orphan_snapshots(limit):\n    return limit - " + string(rune('2'+i)) + "\n",
		}, "cochange gamma+delta "+suffix)
	}

	plan, err := c.Decompose(context.Background(), DecomposeOptions{
		NumShards:      2,
		HistoryCommits: 20,
	})
	if err != nil {
		t.Fatalf("Decompose: %v", err)
	}

	// Confirm temporal edges were discovered.
	foundTemporal := false
	for _, e := range plan.Edges {
		if e.TemporalWeight > 0 && e.CoChangeCount >= 3 {
			foundTemporal = true
			break
		}
	}
	if !foundTemporal {
		t.Fatalf("expected temporal co-change edges with CoChangeCount>=3, got %+v", plan.Edges)
	}

	sAlpha := shardIndexBySymbol(plan, "svc/alpha.go", "LaunchTelemetryProbe")
	sBeta := shardIndexBySymbol(plan, "ops/beta.py", "render_dashboard_banner")
	sGamma := shardIndexBySymbol(plan, "svc/gamma.go", "CompressArchiveStream")
	sDelta := shardIndexBySymbol(plan, "ops/delta.py", "prune_orphan_snapshots")

	if sAlpha < 0 || sAlpha != sBeta {
		t.Errorf("temporal co-change failed to group alpha (%d) and beta (%d) in same shard", sAlpha, sBeta)
	}
	if sGamma < 0 || sGamma != sDelta {
		t.Errorf("temporal co-change failed to group gamma (%d) and delta (%d) in same shard", sGamma, sDelta)
	}
	if sAlpha == sGamma {
		t.Errorf("expected two distinct shards for the two co-change pairs, both landed in shard %d", sAlpha)
	}
	if plan.CrossShardCutWeight != 0 || plan.IsolationRatio != 1.0 {
		t.Errorf("expected zero cut and isolation=1.0, got cut=%.3f isolation=%.4f", plan.CrossShardCutWeight, plan.IsolationRatio)
	}
}

func TestDecomposeSemanticTQSimilarityPullsCrossLanguageChunks(t *testing.T) {
	c := newTestCoordinator(t)

	// Single initial commit (0 temporal edges, 0 syntactic cross-language edges).
	// Each cross-language pair shares rich domain identifiers so TurboQuant cosine similarity
	// pulls parallel backend/frontend layers into the same shard.
	writeAndCommitFiles(t, c, map[string]string{
		"go.mod": "module example.com/semtq\n\ngo 1.24\n",
		"backend/invoice_reconciler.go": `package backend

func ReconcileInvoiceSettlement(invoiceID string, settlementAmount int, ledgerCurrency string) int {
	reconciledTotal := settlementAmount
	if invoiceID != "" && ledgerCurrency != "" {
		return reconciledTotal
	}
	return 0
}
`,
		"frontend/invoice_reconciler.ts": `export function reconcileInvoiceSettlement(invoiceID: string, settlementAmount: number, ledgerCurrency: string): number {
  const reconciledTotal = settlementAmount;
  if (invoiceID !== "" && ledgerCurrency !== "") {
    return reconciledTotal;
  }
  return 0;
}
`,
		"backend/parcel_tracker.go": `package backend

func TrackParcelShipment(trackingCode string, warehouseZone string, carrierPriority int) int {
	shipmentStatus := carrierPriority
	if trackingCode != "" && warehouseZone != "" {
		return shipmentStatus
	}
	return 0
}
`,
		"scripts/parcel_tracker.py": `def track_parcel_shipment(tracking_code, warehouse_zone, carrier_priority):
    shipment_status = carrier_priority
    if tracking_code != "" and warehouse_zone != "":
        return shipment_status
    return 0
`,
	}, "initial parallel layers")

	plan, err := c.Decompose(context.Background(), DecomposeOptions{
		NumShards:         2,
		SemanticThreshold: 0.72,
	})
	if err != nil {
		t.Fatalf("Decompose: %v", err)
	}

	// Confirm semantic edges were produced by TurboQuant.
	semEdgeCount := 0
	for _, e := range plan.Edges {
		if e.SemanticWeight > 0 && e.SemanticCosine >= 0.72 {
			semEdgeCount++
		}
	}
	if semEdgeCount < 2 {
		t.Fatalf("expected at least 2 TurboQuant semantic edges, got %d (edges=%+v)", semEdgeCount, plan.Edges)
	}

	sInvGo := shardIndexBySymbol(plan, "backend/invoice_reconciler.go", "ReconcileInvoiceSettlement")
	sInvTS := shardIndexBySymbol(plan, "frontend/invoice_reconciler.ts", "reconcileInvoiceSettlement")
	sParGo := shardIndexBySymbol(plan, "backend/parcel_tracker.go", "TrackParcelShipment")
	sParPy := shardIndexBySymbol(plan, "scripts/parcel_tracker.py", "track_parcel_shipment")

	if sInvGo < 0 || sInvGo != sInvTS {
		t.Errorf("TQ semantic similarity failed to co-locate Go (%d) and TS (%d) invoice reconcilers", sInvGo, sInvTS)
	}
	if sParGo < 0 || sParGo != sParPy {
		t.Errorf("TQ semantic similarity failed to co-locate Go (%d) and Python (%d) parcel trackers", sParGo, sParPy)
	}
	if sInvGo == sParGo {
		t.Errorf("expected invoice and parcel pairs in separate shards, both landed in %d", sInvGo)
	}
	if plan.IsolationRatio <= 0.5 {
		t.Errorf("expected IsolationRatio > 0.5, got %.4f", plan.IsolationRatio)
	}
}

func TestDecomposeBudgetPathPrefixAndEdgeCases(t *testing.T) {
	t.Run("empty repo", func(t *testing.T) {
		c := newTestCoordinator(t)
		plan, err := c.Decompose(context.Background(), DecomposeOptions{})
		if err != nil {
			t.Fatalf("Decompose empty repo: %v", err)
		}
		if plan.TotalChunks != 0 || plan.ShardCount != 0 || plan.IsolationRatio != 1.0 {
			t.Fatalf("unexpected empty plan: %+v", plan)
		}
	})

	t.Run("canceled context", func(t *testing.T) {
		c := newTestCoordinator(t)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if _, err := c.Decompose(ctx, DecomposeOptions{}); err == nil {
			t.Fatal("expected error for canceled context")
		}
	})

	t.Run("budget auto-sharding and path prefix", func(t *testing.T) {
		c := newTestCoordinator(t)
		pad := strings.Repeat("// padding line for deterministic token volume calculation\n", 12)
		writeAndCommitFiles(t, c, map[string]string{
			"go.mod":           "module example.com/budget\n\ngo 1.24\n",
			"services/a.go":    "package services\n\nfunc ServiceA() int {\n" + pad + "\treturn 1\n}\n\nfunc ServiceB() int {\n" + pad + "\treturn 2\n}\n",
			"services/b.go":    "package services\n\nfunc ServiceC() int {\n" + pad + "\treturn 3\n}\n\nfunc ServiceD() int {\n" + pad + "\treturn 4\n}\n",
			"other/ignored.go": "package other\n\nfunc IgnoredOutsidePrefix() int {\n\treturn 99\n}\n",
		}, "budget test")

		plan, err := c.Decompose(context.Background(), DecomposeOptions{
			PathPrefix:   "services",
			BudgetTokens: 250,
		})
		if err != nil {
			t.Fatalf("Decompose: %v", err)
		}
		if plan.TotalChunks != 4 {
			t.Fatalf("expected 4 chunks under services/, got %d", plan.TotalChunks)
		}
		if plan.ShardCount < 2 {
			t.Fatalf("expected auto-sharding to create >= 2 shards for BudgetTokens=250, got %d", plan.ShardCount)
		}
		for _, sh := range plan.Shards {
			if sh.EstimatedTokens > 250 {
				t.Errorf("shard %s exceeded budget: %d > 250 tokens", sh.ID, sh.EstimatedTokens)
			}
			for _, ch := range sh.Chunks {
				if !strings.HasPrefix(ch.File, "services/") {
					t.Errorf("chunk %s escaped PathPrefix services/", ch.File)
				}
			}
		}
	})
}
