package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/odvcencio/graft/pkg/redact"
	"github.com/odvcencio/graft/pkg/remote"
	"github.com/odvcencio/graft/pkg/repo"
	"github.com/odvcencio/graft/pkg/tqindex"
	"github.com/odvcencio/graft/pkg/userconfig"
	"github.com/spf13/cobra"
)

// Additive next-gen diagnostic payloads (non-breaking extensions to JSONDoctor* types).
type JSONDoctorChunkBlobIndex struct {
	Path    string `json:"path,omitempty"`
	Present bool   `json:"present"`
	Status  string `json:"status"` // "ok", "absent", "corrupt"
	Entries int    `json:"entries"`
	Error   string `json:"error,omitempty"`
}

type JSONDoctorStagingIndex struct {
	Path   string `json:"path,omitempty"`
	Format string `json:"format"` // "gidx-v2", "json-legacy", "absent", "unknown"
	Binary bool   `json:"binary"`
}

type JSONDoctorVectorIndex struct {
	Path               string                  `json:"path,omitempty"`
	PrimaryPresent     bool                    `json:"primaryPresent"`
	PrimaryRecords     int                     `json:"primaryRecords"`
	PrimaryOK          bool                    `json:"primaryOk"`
	PrimaryError       string                  `json:"primaryError,omitempty"`
	PackSidecarCount   int                     `json:"packSidecarCount"`
	PackSidecarRecords int                     `json:"packSidecarRecords"`
	CorruptSidecars    int                     `json:"corruptSidecars,omitempty"`
	Sidecars           []tqindex.SidecarStatus `json:"sidecars,omitempty"`
}

type JSONDoctorStorageHealth struct {
	RepositoryFormatVersion int                      `json:"repositoryFormatVersion"`
	FormatLabel             string                   `json:"formatLabel"`
	ChunkStoreEnabled       bool                     `json:"chunkStoreEnabled"`
	ChunkBlobIndex          JSONDoctorChunkBlobIndex `json:"chunkBlobIndex"`
	StagingIndex            JSONDoctorStagingIndex   `json:"stagingIndex"`
	VectorIndex             JSONDoctorVectorIndex    `json:"vectorIndex"`
}

type JSONDoctorNextGenOutput struct {
	JSONDoctorOutput
	Storage *JSONDoctorStorageHealth `json:"storage,omitempty"`
	Bwrap   *JSONDoctorGlobalTool    `json:"bwrap,omitempty"`
}

type JSONDoctorGlobalNextGenOutput struct {
	JSONDoctorGlobalOutput
	Bwrap JSONDoctorGlobalTool `json:"bwrap"`
}

type JSONDoctorBundleNextGenOutput struct {
	JSONDoctorBundleOutput
	Storage *JSONDoctorStorageHealth `json:"storage,omitempty"`
	Bwrap   *JSONDoctorGlobalTool    `json:"bwrap,omitempty"`
}

var doctorLookPathBwrap = exec.LookPath

func newDoctorCmd() *cobra.Command {
	var jsonFlag bool
	var bundleFlag bool
	var globalFlag bool

	cmd := &cobra.Command{
		Use:   "doctor",
		Short: "Diagnose repository health without modifying data",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if globalFlag {
				if bundleFlag {
					return usageError(cmd, fmt.Errorf("--global cannot be used with --bundle"))
				}
				return runGlobalDoctor(cmd, jsonFlag)
			}

			r, err := openRepoForCommand(cmd, ".")
			if err != nil {
				if !jsonFlag && !bundleFlag && isNotGraftRepositoryError(err) {
					fmt.Fprintln(cmd.OutOrStdout(), "no graft repository found; running global install preflight")
					return runGlobalDoctor(cmd, false)
				}
				return err
			}

			report := r.VerifyIntegrity()
			storage := doctorCollectStorageHealth(r)
			bwrap := doctorProbeBwrap(cmd.Context())
			addDoctorRepositoryDiagnostics(r, report, bwrap)
			if bundleFlag {
				if err := writeJSON(cmd.OutOrStdout(), doctorBundleNextGenToJSON(r, report, storage, bwrap)); err != nil {
					return err
				}
				if !report.OK {
					return repositoryNeedsRepairError(fmt.Errorf("doctor: repository has integrity errors"))
				}
				return nil
			}
			if jsonFlag {
				if err := writeJSON(cmd.OutOrStdout(), doctorNextGenReportToJSON(report, storage, bwrap)); err != nil {
					return err
				}
				if !report.OK {
					return repositoryNeedsRepairError(fmt.Errorf("doctor: repository has integrity errors"))
				}
				return nil
			}

			printDoctorNextGenReport(cmd.OutOrStdout(), report, storage, bwrap)
			if !report.OK {
				return repositoryNeedsRepairError(fmt.Errorf("doctor: repository has integrity errors"))
			}
			return nil
		},
	}

	cmd.Flags().BoolVar(&jsonFlag, "json", false, "output in JSON format")
	cmd.Flags().BoolVar(&bundleFlag, "bundle", false, "output a redacted JSON support bundle")
	cmd.Flags().BoolVar(&globalFlag, "global", false, "check the installed binary, git, and user config without opening a repository")
	return cmd
}

func runGlobalDoctor(cmd *cobra.Command, jsonFlag bool) error {
	report := doctorGlobalNextGenReport(cmd.Context())
	if jsonFlag {
		if err := writeJSON(cmd.OutOrStdout(), report); err != nil {
			return err
		}
		if !report.OK {
			return doctorGlobalFailure()
		}
		return nil
	}

	printDoctorGlobalNextGenReport(cmd.OutOrStdout(), report)
	if !report.OK {
		return doctorGlobalFailure()
	}
	return nil
}

func doctorGlobalFailure() error {
	return newCommandError(
		errorCodeVerificationFailed,
		exitVerificationFailure,
		fmt.Errorf("doctor global: install preflight has errors"),
		"inspect diagnostics; install git or fix user config permissions",
	)
}

func doctorGlobalReport(ctx context.Context) JSONDoctorGlobalOutput {
	out := JSONDoctorGlobalOutput{
		SchemaVersion:                  JSONSchemaVersion,
		GeneratedAt:                    time.Now().UTC().Format(time.RFC3339),
		Version:                        version,
		Commit:                         commit,
		BuildTime:                      buildTime,
		GoVersion:                      runtime.Version(),
		OS:                             runtime.GOOS,
		Arch:                           runtime.GOARCH,
		SupportedRepositoryFormat:      repo.RepositoryFormatVersion,
		SupportedRemoteProtocolVersion: remote.ProtocolVersion,
		Git:                            doctorGlobalGit(ctx),
	}

	bundle := JSONDoctorBundleOutput{}
	out.UserConfig = doctorBundleUserConfig(&bundle)
	out.CollectionErrors = bundle.CollectionErrors

	if !out.Git.Found {
		out.Diagnostics = append(out.Diagnostics, JSONRepositoryDiagnostic{
			Severity: "error",
			Code:     "git_not_found",
			Message:  "git executable was not found in PATH; default graft init uses a Git shadow repository",
			Repair:   "install git, fix PATH, or use graft init --no-git for a pure graft repository",
		})
	} else if out.Git.Error != "" {
		out.Diagnostics = append(out.Diagnostics, JSONRepositoryDiagnostic{
			Severity: "error",
			Code:     "git_version_failed",
			Message:  out.Git.Error,
			Repair:   "verify git is executable with `git --version`",
		})
	}

	if out.UserConfig.ConfigFilePresent && !out.UserConfig.ConfigFileSecure {
		out.Diagnostics = append(out.Diagnostics, JSONRepositoryDiagnostic{
			Severity: "error",
			Code:     "user_config_permissions_insecure",
			Message:  out.UserConfig.ConfigFileWarning,
			Repair:   out.UserConfig.ConfigFileRepair,
		})
	}
	if out.UserConfig.LoadError != "" {
		out.Diagnostics = append(out.Diagnostics, JSONRepositoryDiagnostic{
			Severity: "error",
			Code:     "user_config_load_failed",
			Message:  out.UserConfig.LoadError,
			Repair:   "inspect ~/.graftconfig or rerun graft auth setup",
		})
	}
	for _, collectionErr := range out.CollectionErrors {
		out.Diagnostics = append(out.Diagnostics, JSONRepositoryDiagnostic{
			Severity: "error",
			Code:     "global_doctor_collection_error",
			Message:  collectionErr.Section + ": " + redact.Text(collectionErr.Error),
		})
	}
	if !out.UserConfig.NameConfigured {
		out.Diagnostics = append(out.Diagnostics, JSONRepositoryDiagnostic{
			Severity: "warning",
			Code:     "user_name_not_configured",
			Message:  "global user.name is not configured; commits may need --author or repo-local config",
			Repair:   `graft config --global user.name "Your Name"`,
		})
	}
	if !out.UserConfig.EmailConfigured {
		out.Diagnostics = append(out.Diagnostics, JSONRepositoryDiagnostic{
			Severity: "warning",
			Code:     "user_email_not_configured",
			Message:  "global user.email is not configured; commits may need --author or repo-local config",
			Repair:   `graft config --global user.email "you@example.com"`,
		})
	}

	out.OK = !diagnosticsContainSeverity(out.Diagnostics, "error")
	return out
}

func doctorGlobalNextGenReport(ctx context.Context) JSONDoctorGlobalNextGenOutput {
	base := doctorGlobalReport(ctx)
	bwrap := doctorProbeBwrap(ctx)
	if !bwrap.Found {
		base.Diagnostics = append(base.Diagnostics, JSONRepositoryDiagnostic{
			Severity:  "warning",
			Code:      "bwrap_unavailable",
			Message:   "bubblewrap (bwrap) not found in PATH; coordd ephemeral overlay sandboxes require bwrap on Linux",
			Repair:    "install bubblewrap (e.g. apt install bubblewrap) to enable coordd host-bwrap overlay sandboxes",
			Operation: "sandbox",
		})
	}
	base.OK = !diagnosticsContainSeverity(base.Diagnostics, "error")
	return JSONDoctorGlobalNextGenOutput{
		JSONDoctorGlobalOutput: base,
		Bwrap:                  bwrap,
	}
}

func doctorProbeBwrap(ctx context.Context) JSONDoctorGlobalTool {
	out := JSONDoctorGlobalTool{Name: "bwrap"}
	if runtime.GOOS != "linux" {
		out.Error = fmt.Sprintf("bubblewrap (bwrap) requires linux (current os: %s)", runtime.GOOS)
		return out
	}
	bwrapPath, err := doctorLookPathBwrap("bwrap")
	if err != nil {
		out.Error = err.Error()
		return out
	}
	out.Found = true
	out.Path = bwrapPath
	if ctx == nil {
		ctx = context.Background()
	}
	probeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	var buf bytes.Buffer
	err = repo.RunExternalProcess(repo.ExternalProcessSpec{
		Context: probeCtx,
		Dir:     os.TempDir(),
		Path:    bwrapPath,
		Args:    []string{"--version"},
		Stdout:  &buf,
		Stderr:  &buf,
		Label:   "doctor:bwrap-version",
	})
	if err != nil {
		out.Error = strings.TrimSpace(err.Error())
		return out
	}
	out.Version = strings.TrimSpace(buf.String())
	return out
}

func doctorCollectStorageHealth(r *repo.Repo) JSONDoctorStorageHealth {
	out := JSONDoctorStorageHealth{
		ChunkStoreEnabled: r.IsChunkStoreEnabled(),
	}
	if cfg, err := r.ReadRepositoryConfig(); err == nil && cfg != nil {
		out.RepositoryFormatVersion = cfg.RepositoryFormatVersion
	}
	switch {
	case out.RepositoryFormatVersion >= 2:
		out.FormatLabel = fmt.Sprintf("v%d", out.RepositoryFormatVersion)
	case out.RepositoryFormatVersion == 1:
		out.FormatLabel = "v1"
	default:
		out.FormatLabel = "legacy"
	}

	out.ChunkBlobIndex = doctorInspectChunkBlobIndex(r)
	out.StagingIndex = doctorInspectStagingIndex(r)
	out.VectorIndex = doctorInspectVectorIndex(r)
	return out
}

func doctorInspectChunkBlobIndex(r *repo.Repo) JSONDoctorChunkBlobIndex {
	base := r.CommonDir
	if base == "" {
		base = r.GraftDir
	}
	idxPath := filepath.Join(base, "objects", "chunk_blobs.idx")
	out := JSONDoctorChunkBlobIndex{
		Path:   ".graft/objects/chunk_blobs.idx",
		Status: "absent",
	}
	data, err := os.ReadFile(idxPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return out
		}
		out.Present = true
		out.Status = "corrupt"
		out.Error = err.Error()
		return out
	}
	out.Present = true
	entries, parseErr := validateChunkBlobIndexFile(data)
	if parseErr != nil {
		out.Status = "corrupt"
		out.Error = parseErr.Error()
		return out
	}
	out.Status = "ok"
	out.Entries = entries
	return out
}

// validateChunkBlobIndexFile checks the GCBI v1 magic, version, entry count,
// length, and trailing SHA-256 checksum of .graft/objects/chunk_blobs.idx.
func validateChunkBlobIndexFile(data []byte) (int, error) {
	const (
		headerSize = 4 + 2 + 4
		entrySize  = 32 + 32
	)
	if len(data) < headerSize+sha256.Size {
		return 0, fmt.Errorf("chunk blob index too short: %d bytes", len(data))
	}
	if !bytes.Equal(data[:4], []byte{'G', 'C', 'B', 'I'}) {
		return 0, fmt.Errorf("invalid chunk blob index magic %q", data[:4])
	}
	body := data[:len(data)-sha256.Size]
	wantSum := data[len(data)-sha256.Size:]
	gotSum := sha256.Sum256(body)
	if !bytes.Equal(gotSum[:], wantSum) {
		return 0, fmt.Errorf("chunk blob index checksum mismatch")
	}
	ver := binary.BigEndian.Uint16(body[4:6])
	if ver != 1 {
		return 0, fmt.Errorf("unsupported chunk blob index version %d", ver)
	}
	count := uint64(binary.BigEndian.Uint32(body[6:10]))
	payload := uint64(len(body) - headerSize)
	if payload%entrySize != 0 || payload/entrySize != count {
		return 0, fmt.Errorf("chunk blob index length mismatch")
	}
	return int(count), nil
}

func doctorInspectStagingIndex(r *repo.Repo) JSONDoctorStagingIndex {
	idxPath := filepath.Join(r.GraftDir, "index")
	out := JSONDoctorStagingIndex{
		Path:   ".graft/index",
		Format: "absent",
	}
	data, err := os.ReadFile(idxPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return out
		}
		out.Format = "unknown"
		return out
	}
	if len(data) >= 6 && bytes.Equal(data[:4], []byte{'G', 'I', 'D', 'X'}) {
		ver := binary.BigEndian.Uint16(data[4:6])
		out.Format = fmt.Sprintf("gidx-v%d", ver)
		out.Binary = true
		return out
	}
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) > 0 && trimmed[0] == '{' {
		out.Format = "json-legacy"
		out.Binary = false
		return out
	}
	out.Format = "unknown"
	return out
}

func doctorInspectVectorIndex(r *repo.Repo) JSONDoctorVectorIndex {
	vecPath := r.VectorsIndexPath()
	out := JSONDoctorVectorIndex{
		Path:      ".graft/objects/vectors.gtqv",
		PrimaryOK: true,
	}
	if _, err := os.Stat(vecPath); err == nil {
		out.PrimaryPresent = true
		recs, vErr := tqindex.VerifyFile(vecPath)
		if vErr != nil {
			out.PrimaryOK = false
			out.PrimaryError = vErr.Error()
		} else {
			out.PrimaryRecords = recs
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		out.PrimaryPresent = true
		out.PrimaryOK = false
		out.PrimaryError = err.Error()
	}

	if sidecars, err := tqindex.VerifySidecars(r.VectorPackDir()); err == nil && len(sidecars) > 0 {
		out.PackSidecarCount = len(sidecars)
		cleanSidecars := make([]tqindex.SidecarStatus, 0, len(sidecars))
		for _, sc := range sidecars {
			scCopy := sc
			scCopy.Path = filepath.ToSlash(filepath.Join(".graft", "objects", "pack", sc.Name))
			cleanSidecars = append(cleanSidecars, scCopy)
			if sc.OK {
				out.PackSidecarRecords += sc.Records
			} else {
				out.CorruptSidecars++
			}
		}
		out.Sidecars = cleanSidecars
	}
	return out
}

func doctorGlobalGit(ctx context.Context) JSONDoctorGlobalTool {
	out := JSONDoctorGlobalTool{Name: "git"}
	gitPath, err := exec.LookPath("git")
	if err != nil {
		out.Error = err.Error()
		return out
	}
	out.Found = true
	out.Path = gitPath
	raw, err := runGitCaptureWithLabel(ctx, os.TempDir(), "doctor-git-version", "--version")
	if err != nil {
		out.Error = err.Error()
		return out
	}
	out.Version = strings.TrimSpace(string(raw))
	return out
}

func diagnosticsContainSeverity(diagnostics []JSONRepositoryDiagnostic, severity string) bool {
	for _, diagnostic := range diagnostics {
		if diagnostic.Severity == severity {
			return true
		}
	}
	return false
}

func isNotGraftRepositoryError(err error) bool {
	return err != nil && strings.Contains(err.Error(), "not a graft repository")
}

func addDoctorRepositoryDiagnostics(r *repo.Repo, report *repo.RepositoryIntegrityReport, bwrap ...JSONDoctorGlobalTool) {
	if report == nil {
		return
	}
	for _, diagnostic := range doctorRemoteTransportDiagnostics(r) {
		report.Diagnostics = append(report.Diagnostics, diagnostic)
		if diagnostic.Severity == repo.DiagnosticError {
			report.OK = false
		}
	}
	if len(bwrap) > 0 && !bwrap[0].Found {
		report.Diagnostics = append(report.Diagnostics, repo.RepositoryDiagnostic{
			Severity:  repo.DiagnosticWarning,
			Code:      "bwrap_unavailable",
			Message:   "bubblewrap (bwrap) not found in PATH; coordd ephemeral overlay sandboxes require bwrap on Linux",
			Repair:    "install bubblewrap (e.g. apt install bubblewrap) to enable coordd host-bwrap overlay sandboxes",
			Operation: "sandbox",
		})
	}
	sort.SliceStable(report.Diagnostics, func(i, j int) bool {
		si := doctorDiagnosticSeverityRank(report.Diagnostics[i].Severity)
		sj := doctorDiagnosticSeverityRank(report.Diagnostics[j].Severity)
		if si != sj {
			return si > sj
		}
		if report.Diagnostics[i].Code != report.Diagnostics[j].Code {
			return report.Diagnostics[i].Code < report.Diagnostics[j].Code
		}
		return report.Diagnostics[i].Message < report.Diagnostics[j].Message
	})
}

func doctorRemoteTransportDiagnostics(r *repo.Repo) []repo.RepositoryDiagnostic {
	cfg, err := r.ReadConfig()
	if err != nil {
		return nil
	}
	names := make([]string, 0, len(cfg.Remotes))
	for name := range cfg.Remotes {
		names = append(names, name)
	}
	sort.Strings(names)

	var out []repo.RepositoryDiagnostic
	for _, name := range names {
		rawURL := strings.TrimSpace(cfg.Remotes[name])
		if rawURL == "" {
			continue
		}
		remoteURL := rawURL
		if _, canonical, err := parseRemoteSpec(rawURL); err == nil {
			remoteURL = canonical
		}
		warning := remoteTransportTrustWarning(remoteURL)
		if warning == "" {
			continue
		}
		out = append(out, repo.RepositoryDiagnostic{
			Severity:  repo.DiagnosticWarning,
			Code:      "remote_transport_insecure",
			Message:   fmt.Sprintf("remote %q: %s", name, warning),
			Repair:    fmt.Sprintf("graft remote set-url %s https://... (or use --allow-insecure only for trusted development remotes)", name),
			Operation: "remote",
		})
	}
	return out
}

func doctorDiagnosticSeverityRank(severity repo.DiagnosticSeverity) int {
	switch severity {
	case repo.DiagnosticError:
		return 3
	case repo.DiagnosticWarning:
		return 2
	default:
		return 1
	}
}

func printDoctorGlobalReport(out io.Writer, report JSONDoctorGlobalOutput) {
	if report.OK {
		fmt.Fprintln(out, "ok: graft install preflight passed")
	} else {
		fmt.Fprintln(out, "graft install preflight: errors found")
	}
	fmt.Fprintf(out, "graft: %s (commit %s, built %s)\n", report.Version, report.Commit, report.BuildTime)
	fmt.Fprintf(out, "go: %s %s/%s\n", report.GoVersion, report.OS, report.Arch)
	if report.Git.Found {
		versionText := report.Git.Version
		if versionText == "" {
			versionText = "version unavailable"
		}
		fmt.Fprintf(out, "git: %s (%s)\n", versionText, report.Git.Path)
	} else {
		fmt.Fprintf(out, "git: not found\n")
	}
	if report.UserConfig.ConfigFilePresent {
		state := "secure"
		if !report.UserConfig.ConfigFileSecure {
			state = "insecure"
		}
		fmt.Fprintf(out, "user config: present, %s", state)
		if report.UserConfig.ConfigFileMode != "" {
			fmt.Fprintf(out, " (%s)", report.UserConfig.ConfigFileMode)
		}
		fmt.Fprintln(out)
	} else {
		fmt.Fprintln(out, "user config: not present")
	}
	if report.UserConfig.Loaded {
		fmt.Fprintf(out, "identity: name=%t email=%t authToken=%t profiles=%d\n",
			report.UserConfig.NameConfigured,
			report.UserConfig.EmailConfigured,
			report.UserConfig.TokenSet,
			len(report.UserConfig.Profiles),
		)
	}
	printDoctorGlobalDiagnostics(out, report.Diagnostics)
}

func printDoctorGlobalNextGenReport(out io.Writer, report JSONDoctorGlobalNextGenOutput) {
	if report.OK {
		fmt.Fprintln(out, "ok: graft install preflight passed")
	} else {
		fmt.Fprintln(out, "graft install preflight: errors found")
	}
	fmt.Fprintf(out, "graft: %s (commit %s, built %s)\n", report.Version, report.Commit, report.BuildTime)
	fmt.Fprintf(out, "go: %s %s/%s\n", report.GoVersion, report.OS, report.Arch)
	if report.Git.Found {
		versionText := report.Git.Version
		if versionText == "" {
			versionText = "version unavailable"
		}
		fmt.Fprintf(out, "git: %s (%s)\n", versionText, report.Git.Path)
	} else {
		fmt.Fprintf(out, "git: not found\n")
	}
	if report.Bwrap.Found {
		versionText := report.Bwrap.Version
		if versionText == "" {
			versionText = "available"
		}
		fmt.Fprintf(out, "bwrap: %s (%s)\n", versionText, report.Bwrap.Path)
	} else {
		fmt.Fprintf(out, "bwrap: not found (coordd ephemeral overlay sandboxes unavailable)\n")
	}
	if report.UserConfig.ConfigFilePresent {
		state := "secure"
		if !report.UserConfig.ConfigFileSecure {
			state = "insecure"
		}
		fmt.Fprintf(out, "user config: present, %s", state)
		if report.UserConfig.ConfigFileMode != "" {
			fmt.Fprintf(out, " (%s)", report.UserConfig.ConfigFileMode)
		}
		fmt.Fprintln(out)
	} else {
		fmt.Fprintln(out, "user config: not present")
	}
	if report.UserConfig.Loaded {
		fmt.Fprintf(out, "identity: name=%t email=%t authToken=%t profiles=%d\n",
			report.UserConfig.NameConfigured,
			report.UserConfig.EmailConfigured,
			report.UserConfig.TokenSet,
			len(report.UserConfig.Profiles),
		)
	}
	printDoctorGlobalDiagnostics(out, report.Diagnostics)
}

func printDoctorGlobalDiagnostics(out io.Writer, diagnostics []JSONRepositoryDiagnostic) {
	if len(diagnostics) == 0 {
		return
	}
	for _, d := range diagnostics {
		fmt.Fprintf(out, "%s [%s]: %s\n", d.Severity, d.Code, d.Message)
		if d.Repair != "" {
			fmt.Fprintf(out, "  repair: %s\n", d.Repair)
		}
	}
}

func doctorReportToJSON(report *repo.RepositoryIntegrityReport) JSONDoctorOutput {
	out := JSONDoctorOutput{
		SchemaVersion: JSONSchemaVersion,
		OK:            report.OK,
		LooseObjects:  report.LooseObjects,
		PackFiles:     report.PackFiles,
		PackObjects:   report.PackObjects,
	}
	for _, d := range report.Diagnostics {
		out.Diagnostics = append(out.Diagnostics, repositoryDiagnosticToJSON(d))
	}
	return out
}

func doctorNextGenReportToJSON(report *repo.RepositoryIntegrityReport, storage JSONDoctorStorageHealth, bwrap JSONDoctorGlobalTool) JSONDoctorNextGenOutput {
	stCopy := storage
	bwCopy := bwrap
	return JSONDoctorNextGenOutput{
		JSONDoctorOutput: doctorReportToJSON(report),
		Storage:          &stCopy,
		Bwrap:            &bwCopy,
	}
}

func doctorBundleNextGenToJSON(r *repo.Repo, report *repo.RepositoryIntegrityReport, storage JSONDoctorStorageHealth, bwrap JSONDoctorGlobalTool) JSONDoctorBundleNextGenOutput {
	stCopy := storage
	bwCopy := bwrap
	return JSONDoctorBundleNextGenOutput{
		JSONDoctorBundleOutput: doctorBundleToJSON(r, report),
		Storage:                &stCopy,
		Bwrap:                  &bwCopy,
	}
}

func printDoctorNextGenReport(out io.Writer, report *repo.RepositoryIntegrityReport, storage JSONDoctorStorageHealth, bwrap JSONDoctorGlobalTool) {
	if report.OK {
		fmt.Fprintf(out, "ok: repository metadata and objects verified\n")
	} else {
		fmt.Fprintf(out, "repository health: errors found\n")
	}
	fmt.Fprintf(
		out,
		"objects: %d loose, %d pack file(s), %d packed object(s)\n",
		report.LooseObjects,
		report.PackFiles,
		report.PackObjects,
	)
	fmt.Fprintf(
		out,
		"format: %s (chunk_store=%t), chunk_blobs.idx: %s (%d entries)\n",
		storage.FormatLabel,
		storage.ChunkStoreEnabled,
		storage.ChunkBlobIndex.Status,
		storage.ChunkBlobIndex.Entries,
	)
	fmt.Fprintf(out, "staging index: %s\n", storage.StagingIndex.Format)
	vecState := "ok"
	if !storage.VectorIndex.PrimaryPresent {
		vecState = "absent"
	} else if !storage.VectorIndex.PrimaryOK {
		vecState = "corrupt"
	}
	if storage.VectorIndex.CorruptSidecars > 0 {
		fmt.Fprintf(
			out,
			"vectors (GTQV): primary %s (%d record(s)), %d pack sidecar(s) (%d record(s), %d corrupt)\n",
			vecState,
			storage.VectorIndex.PrimaryRecords,
			storage.VectorIndex.PackSidecarCount,
			storage.VectorIndex.PackSidecarRecords,
			storage.VectorIndex.CorruptSidecars,
		)
	} else {
		fmt.Fprintf(
			out,
			"vectors (GTQV): primary %s (%d record(s)), %d pack sidecar(s) (%d record(s))\n",
			vecState,
			storage.VectorIndex.PrimaryRecords,
			storage.VectorIndex.PackSidecarCount,
			storage.VectorIndex.PackSidecarRecords,
		)
	}
	if bwrap.Found {
		ver := bwrap.Version
		if ver == "" {
			ver = "available"
		}
		fmt.Fprintf(out, "sandbox (bwrap): %s\n", ver)
	} else {
		fmt.Fprintf(out, "sandbox (bwrap): unavailable (coordd overlay sandboxes disabled)\n")
	}
	if len(report.Diagnostics) == 0 {
		return
	}
	for _, d := range report.Diagnostics {
		fmt.Fprintf(out, "%s [%s]: %s\n", d.Severity, d.Code, d.Message)
		if d.Ref != "" {
			fmt.Fprintf(out, "  ref: %s\n", d.Ref)
		}
		if d.Path != "" {
			fmt.Fprintf(out, "  path: %s\n", d.Path)
		}
		if d.Object != "" {
			fmt.Fprintf(out, "  object: %s\n", d.Object)
		}
		if d.Repair != "" {
			fmt.Fprintf(out, "  repair: %s\n", d.Repair)
		}
	}
}

func printDoctorReport(out io.Writer, report *repo.RepositoryIntegrityReport) {
	if report.OK {
		fmt.Fprintf(out, "ok: repository metadata and objects verified\n")
	} else {
		fmt.Fprintf(out, "repository health: errors found\n")
	}
	fmt.Fprintf(
		out,
		"objects: %d loose, %d pack file(s), %d packed object(s)\n",
		report.LooseObjects,
		report.PackFiles,
		report.PackObjects,
	)
	if len(report.Diagnostics) == 0 {
		return
	}
	for _, d := range report.Diagnostics {
		fmt.Fprintf(out, "%s [%s]: %s\n", d.Severity, d.Code, d.Message)
		if d.Ref != "" {
			fmt.Fprintf(out, "  ref: %s\n", d.Ref)
		}
		if d.Path != "" {
			fmt.Fprintf(out, "  path: %s\n", d.Path)
		}
		if d.Object != "" {
			fmt.Fprintf(out, "  object: %s\n", d.Object)
		}
		if d.Repair != "" {
			fmt.Fprintf(out, "  repair: %s\n", d.Repair)
		}
	}
}

func doctorBundleToJSON(r *repo.Repo, report *repo.RepositoryIntegrityReport) JSONDoctorBundleOutput {
	bundle := JSONDoctorBundleOutput{
		SchemaVersion: JSONSchemaVersion,
		GeneratedAt:   time.Now().UTC().Format(time.RFC3339),
		Verify:        doctorReportToJSON(report),
		Environment: JSONDoctorBundleEnvironment{
			GoVersion: runtime.Version(),
			OS:        runtime.GOOS,
			Arch:      runtime.GOARCH,
		},
		Protocol: doctorBundleProtocol(r),
		Redaction: JSONDoctorBundleRedaction{
			SecretsIncluded: false,
			SourceIncluded:  false,
			Notes: []string{
				"tokens, passwords, userinfo, signing-key paths, and source contents are omitted or redacted",
			},
		},
	}

	bundle.Repository = doctorBundleRepository(r, &bundle)
	bundle.UserConfig = doctorBundleUserConfig(&bundle)
	bundle.Hooks = doctorBundleHooks(r, &bundle)

	if status, err := r.GitShadowStatus(); err != nil {
		bundle.CollectionErrors = append(bundle.CollectionErrors, JSONDoctorBundleCollectionError{
			Section: "gitShadow",
			Error:   redact.Text(err.Error()),
		})
		bundle.GitShadow = repairGitShadowStatusToJSON(status)
	} else {
		bundle.GitShadow = repairGitShadowStatusToJSON(status)
	}

	if entries, err := r.ReadReflog("HEAD", 10); err != nil {
		bundle.CollectionErrors = append(bundle.CollectionErrors, JSONDoctorBundleCollectionError{
			Section: "recentReflog",
			Error:   redact.Text(err.Error()),
		})
	} else {
		for _, entry := range entries {
			bundle.RecentReflog = append(bundle.RecentReflog, JSONDoctorBundleReflogEntry{
				Ref:       entry.Ref,
				OldHash:   string(entry.OldHash),
				NewHash:   string(entry.NewHash),
				Timestamp: entry.Timestamp,
				Reason:    redact.Text(entry.Reason),
			})
		}
	}

	return bundle
}

func doctorBundleProtocol(r *repo.Repo) JSONDoctorBundleProtocol {
	contract := remote.SupportedProtocolContract()
	out := JSONDoctorBundleProtocol{
		SupportedRepositoryFormat:      repo.RepositoryFormatVersion,
		SupportedRemoteProtocolVersion: contract.ProtocolVersion,
		Documentation:                  contract.Documentation,
		ClientCapabilities:             append([]string(nil), contract.ClientCapabilities...),
		TransportCount:                 len(contract.Transports),
		EndpointCount:                  len(contract.Endpoints),
	}
	for _, capability := range contract.DefinedCapabilities {
		out.DefinedCapabilities = append(out.DefinedCapabilities, capability.Name)
	}
	for _, limit := range contract.ServerLimits {
		out.ServerLimitKeys = append(out.ServerLimitKeys, limit.Name)
	}
	for _, limit := range contract.ResponseLimits {
		out.ResponseLimits = append(out.ResponseLimits, JSONDoctorBundleProtocolResponseLimit{
			Name:  limit.Name,
			Bytes: limit.Bytes,
		})
	}
	if r != nil {
		for _, diagnostic := range doctorRemoteTransportDiagnostics(r) {
			out.Diagnostics = append(out.Diagnostics, repositoryDiagnosticToJSON(diagnostic))
		}
	}
	return out
}

func doctorBundleRepository(r *repo.Repo, bundle *JSONDoctorBundleOutput) JSONDoctorBundleRepository {
	out := JSONDoctorBundleRepository{}
	if cfg, err := r.ReadRepositoryConfig(); err != nil {
		bundle.CollectionErrors = append(bundle.CollectionErrors, JSONDoctorBundleCollectionError{
			Section: "repositoryConfig",
			Error:   redact.Text(err.Error()),
		})
	} else {
		out.RepositoryFormatVersion = cfg.RepositoryFormatVersion
		out.ObjectHash = cfg.ObjectHash
		out.Features = cfg.Features
	}

	if branch, err := r.CurrentBranch(); err == nil {
		out.CurrentBranch = branch
	}
	if head, err := r.ResolveRef("HEAD"); err == nil {
		out.Head = string(head)
	}

	cfg, err := r.ReadConfig()
	if err != nil {
		bundle.CollectionErrors = append(bundle.CollectionErrors, JSONDoctorBundleCollectionError{
			Section: "repoConfig",
			Error:   redact.Text(err.Error()),
		})
		return out
	}
	if cfg.User != nil {
		out.User.NameConfigured = strings.TrimSpace(cfg.User.Name) != ""
		out.User.EmailConfigured = strings.TrimSpace(cfg.User.Email) != ""
	}
	remoteNames := make([]string, 0, len(cfg.Remotes))
	for name := range cfg.Remotes {
		remoteNames = append(remoteNames, name)
	}
	sort.Strings(remoteNames)
	for _, name := range remoteNames {
		out.Remotes = append(out.Remotes, JSONDoctorBundleRemote{
			Name: name,
			URL:  redactSupportURL(cfg.Remotes[name]),
		})
	}
	return out
}

func doctorBundleHooks(r *repo.Repo, bundle *JSONDoctorBundleOutput) JSONDoctorBundleHooks {
	out := JSONDoctorBundleHooks{}
	cfg, err := r.ReadConfig()
	if err != nil {
		bundle.CollectionErrors = append(bundle.CollectionErrors, JSONDoctorBundleCollectionError{
			Section: "hookTrust",
			Error:   redact.Text(err.Error()),
		})
	} else if cfg.Hooks != nil {
		out.Configured = true
		out.Trusted = cfg.Hooks.Trusted
		out.TrustedAt = cfg.Hooks.TrustedAt
	}

	hooksTomlPath := filepath.Join(r.RootDir, "hooks.toml")
	if _, err := os.Stat(hooksTomlPath); err == nil {
		out.HooksTomlPresent = true
	} else if err != nil && !os.IsNotExist(err) {
		bundle.CollectionErrors = append(bundle.CollectionErrors, JSONDoctorBundleCollectionError{
			Section: "hooksToml",
			Error:   redact.Text(err.Error()),
		})
	}

	hooksDir := filepath.Join(r.GraftDir, "hooks")
	entries, err := os.ReadDir(hooksDir)
	if err == nil {
		for _, entry := range entries {
			if entry.IsDir() {
				continue
			}
			info, infoErr := entry.Info()
			if infoErr != nil {
				bundle.CollectionErrors = append(bundle.CollectionErrors, JSONDoctorBundleCollectionError{
					Section: "hooksDir",
					Error:   redact.Text(infoErr.Error()),
				})
				continue
			}
			if info.Mode()&0o111 != 0 {
				out.ExecutableHooks = append(out.ExecutableHooks, entry.Name())
			}
		}
		sort.Strings(out.ExecutableHooks)
	} else if !os.IsNotExist(err) {
		bundle.CollectionErrors = append(bundle.CollectionErrors, JSONDoctorBundleCollectionError{
			Section: "hooksDir",
			Error:   redact.Text(err.Error()),
		})
	}

	if !out.Trusted && (out.HooksTomlPresent || len(out.ExecutableHooks) > 0) {
		out.Warning = "repo-provided hooks are present but untrusted and will be skipped"
		out.Repair = "graft config hooks.trusted true"
	}
	return out
}

func doctorBundleUserConfig(bundle *JSONDoctorBundleOutput) JSONDoctorBundleUserConfig {
	out := JSONDoctorBundleUserConfig{}
	status, statusErr := userconfig.CheckPermissions()
	if statusErr == nil {
		out.ConfigFilePresent = status.Exists
		out.ConfigFileSecure = status.Secure
		out.ConfigFileWarning = status.Warning
		out.ConfigFileRepair = status.Repair
		if status.Exists {
			out.ConfigFileMode = status.Mode.String()
		}
	} else {
		bundle.CollectionErrors = append(bundle.CollectionErrors, JSONDoctorBundleCollectionError{
			Section: "userConfigPermissions",
			Error:   redact.Text(statusErr.Error()),
		})
	}

	cfg, err := userconfig.Load()
	if err != nil {
		out.LoadError = redact.Text(err.Error())
		bundle.CollectionErrors = append(bundle.CollectionErrors, JSONDoctorBundleCollectionError{
			Section: "userConfig",
			Error:   redact.Text(err.Error()),
		})
		return out
	}
	out.Loaded = true
	out.NameConfigured = strings.TrimSpace(cfg.Name) != ""
	out.EmailConfigured = strings.TrimSpace(cfg.Email) != ""
	out.DefaultOrchardURL = redactSupportURL(cfg.DefaultOrchardURL())
	out.TokenSet = strings.TrimSpace(cfg.Token) != ""
	out.UsernameConfigured = strings.TrimSpace(cfg.Username) != ""
	out.OwnerConfigured = strings.TrimSpace(cfg.Owner) != ""
	out.SigningKeyConfigured = strings.TrimSpace(cfg.SigningKeyPath) != ""
	out.AutoSign = cfg.AutoSign
	out.Workspaces = len(cfg.Workspaces)

	for _, host := range cfg.OrchardProfileHosts() {
		profile := cfg.OrchardProfile(host)
		out.Profiles = append(out.Profiles, JSONDoctorBundleOrchardProfile{
			Host:               redactSupportURL(host),
			TokenSet:           strings.TrimSpace(profile.Token) != "",
			UsernameConfigured: strings.TrimSpace(profile.Username) != "",
			OwnerConfigured:    strings.TrimSpace(profile.Owner) != "",
		})
	}

	return out
}

func redactSupportURL(raw string) string {
	return redact.URL(raw)
}
