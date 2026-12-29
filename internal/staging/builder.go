// Package staging materializes complete, isolated Polytoken validation staging
// roots for the polytoken-quota reconciler. It copies the global configuration
// into a private directory using exactly the staging read allowlist —
// config.yaml plus *.md definitions under facets/ and subagents/
// (policy.InStagingAllowlist) — applies the reconciler's managed edits inside
// staging only, and creates a co-located neutral working directory with no
// .polytoken. Any other file in a source root is never read, never staged, and
// never fails staging, so foreign or secret-bearing files (ephemeral runtime
// state, a stray watchdog.env, credentials.json) can neither contaminate nor
// break a reconcile.
//
// Live source files are never mutated: edits are translated to document.Edit
// calls and applied to staged copies. The staged candidate is the sole transient
// exception to the "no secrets persisted" rule: auth values are either replaced
// with schema-valid inert placeholders (AuthInert) or retained with restrictive
// permissions and guaranteed deletion (AuthTransientSource). AuthUndecided fails
// closed. Staging roots are deleted on every exit path — success, render error,
// cancellation, and timeout.
package staging

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"

	"github.com/geofffranks/polytoken-quota/internal/document"
	"github.com/geofffranks/polytoken-quota/internal/policy"
	"github.com/geofffranks/polytoken-quota/internal/reconcile"
	"github.com/geofffranks/polytoken-quota/internal/target"
	"gopkg.in/yaml.v3"
)

// AuthMode selects how secret-bearing auth values are handled in staging. The
// coordinator (Task 12) selects exactly one from contract evidence; this
// package implements all three branches.
type AuthMode uint8

const (
	// AuthUndecided is the zero value and fail-closed default: Build returns an
	// error rather than producing a candidate with ambiguous auth handling.
	AuthUndecided AuthMode = iota
	// AuthInert replaces secret-bearing auth values with schema-valid inert
	// placeholders, so no source secret is ever present in staging.
	AuthInert
	// AuthTransientSource retains the source auth values verbatim, relying on
	// restrictive file permissions (0600) and guaranteed cleanup.
	AuthTransientSource
)

// Candidate is a materialized validation staging root. ConfigDir is the complete
// standalone configuration directory (passed to --config-dir); WorkingDir is the
// co-located neutral directory with no .polytoken (passed to --working-dir).
// Root is the parent cleaned up alongside both. Cleanup removes Root and is
// idempotent.
//
// PublishDir holds real-content copies of managed files (no secret redaction)
// with the plan's edits applied. It is the source for publication so that the
// inert placeholders used in ConfigDir for validation never reach live files.
// When empty (no plan edits, or the builder was constructed without a plan),
// callers fall back to ConfigDir.
//
// AuthEnvRefs names the environment variables referenced (${VAR}) by the auth
// of catalog/dynamic providers whose real values are preserved in the staged
// ConfigDir. The validator resolves and threads exactly these into the Polytoken
// subprocess so polytoken doctor can expand them for its live dynamic-catalog
// fetch. It is empty for static-only configs, leaving subprocess env isolation
// unchanged.
type Candidate struct {
	Root             string
	ConfigDir        string
	WorkingDir       string
	UserConfigDir    string
	PublishDir       string
	TargetID         string
	AuthEnvRefs      []string
	SourceConfigHash [32]byte
	cleanup          func() error
}

// Cleanup removes the staging root and neutral working directory. It is
// idempotent: subsequent calls return the first call's result without redoing
// work.
func (c Candidate) Cleanup() error {
	if c.cleanup == nil {
		return nil
	}
	return c.cleanup()
}

// retainPrefix marks a retained diagnostic snapshot. It deliberately does not
// match the build claim prefix ("quota-stage-", see stageRoot): a retained
// candidate must be invisible to Build's deterministic stale-root claim, which
// RemoveAll's quota-stage-<id> at the start of every build. Retention that a
// subsequent reconcile silently destroys is not retention (pq-m4k7).
const retainPrefix = "quota-retain-"

// Retain moves the candidate's staging root out of the deterministic build
// claim path to quota-retain-<target-id> in the same parent directory, and
// returns the retained path. A prior retained snapshot for the same target is
// replaced, so repeated keep-staging runs leave at most one retained root per
// target. After Retain, Cleanup still targets the now-vacated build path and
// the retained snapshot survives it; the caller must not Retain a candidate
// twice.
func (c Candidate) Retain() (string, error) {
	if c.Root == "" {
		return "", errors.New("staging: retain candidate with no root")
	}
	retained := filepath.Join(filepath.Dir(c.Root), retainPrefix+sanitizeID(c.TargetID))
	if err := os.RemoveAll(retained); err != nil {
		return "", fmt.Errorf("staging: clear prior retained root: %w", err)
	}
	if err := os.Rename(c.Root, retained); err != nil {
		return "", fmt.Errorf("staging: retain staging root: %w", err)
	}
	return retained, nil
}

// WithoutCleanup returns a copy of the candidate whose Cleanup is a no-op. It
// is used by callers that validate the candidate through a validator (e.g.
// validate.Runner) which calls Cleanup on completion, but then need the staged
// files to remain on disk for a subsequent publish step. The caller retains the
// original candidate (or the returned copy's Root) and is responsible for
// removing the staging root once publish has consumed the staged files.
func (c Candidate) WithoutCleanup() Candidate {
	out := c
	out.cleanup = nil
	return out
}

// Layer is one source layer's materialized contents: the config.yaml bytes and
// every allowlisted file under the layer's configuration root, keyed by
// forward-slash relative path. Bytes are returned verbatim; no environment
// expansion occurs. Files contains exactly the staging read allowlist
// (policy.InStagingAllowlist): nothing outside config.yaml, facets/**/*.md,
// and subagents/**/*.md. The production reader enforces this at discovery;
// injected custom Sources must honor the same contract, and the builder
// defensively drops anything wider before staging.
type Layer struct {
	Config []byte
	Files  map[string][]byte
}

// SourceMaterializer reads the global source. Production uses filesystem reads;
// tests may provide fixture-backed implementations.
type SourceMaterializer interface {
	Global(ctx context.Context) (Layer, error)
}

// Builder materializes isolated validation staging roots. TempRoot is the parent
// utility temporary directory; AuthMode selects the auth branch; Sources reads
// the canonical source layers.
type Builder struct {
	TempRoot string
	AuthMode AuthMode
	Sources  SourceMaterializer
}

// Build materializes a complete standalone staging root for res, applies plan's
// managed edits inside staging only, and returns a Candidate whose WorkingDir is
// neutral (no .polytoken) and never the live project root. On any failure
// (render error, cancellation, timeout) the partial staging root is removed
// before the error is returned.
func (b Builder) Build(ctx context.Context, res target.Resolved, plan reconcile.Plan) (Candidate, error) {
	if b.AuthMode == AuthUndecided {
		return Candidate{}, errors.New("staging: auth mode is undecided")
	}
	if b.Sources == nil {
		return Candidate{}, errors.New("staging: no source materializer configured")
	}
	if b.TempRoot == "" {
		return Candidate{}, errors.New("staging: no temp root configured")
	}
	if err := ctx.Err(); err != nil {
		return Candidate{}, err
	}

	root := stageRoot(b.TempRoot, res.ID)
	configDir := filepath.Join(root, configSubdir)
	userConfigDir := filepath.Join(root, userConfigSubdir)
	workDir := filepath.Join(root, workSubdir)
	// Claim the deterministic root exclusively for this build: remove any
	// stale prior root (or a symlink planted at the path, which RemoveAll
	// deletes without following), then create it fresh with os.Mkdir so no
	// stale files, foreign ownership, or redirection survive into this
	// candidate. The coordinator serializes builds per target under the
	// advisory lock, so the exclusive create cannot race a sibling build.
	if err := os.MkdirAll(b.TempRoot, dirPerm); err != nil {
		return Candidate{}, fmt.Errorf("staging: create temp root: %w", err)
	}
	if err := os.RemoveAll(root); err != nil {
		return Candidate{}, fmt.Errorf("staging: clear stale staging root: %w", err)
	}
	if err := os.Mkdir(root, dirPerm); err != nil {
		return Candidate{}, fmt.Errorf("staging: create staging root: %w", err)
	}
	if err := os.MkdirAll(configDir, dirPerm); err != nil {
		return Candidate{}, fmt.Errorf("staging: create config dir: %w", err)
	}
	publishDir := filepath.Join(root, publishSubdir)
	if err := os.MkdirAll(publishDir, dirPerm); err != nil {
		return Candidate{}, fmt.Errorf("staging: create publish dir: %w", err)
	}
	cleanup := newCleanup(root)
	var authEnvRefs []string
	var sourceConfigHash [32]byte
	if err := b.stage(ctx, configDir, userConfigDir, publishDir, workDir, plan, &authEnvRefs, &sourceConfigHash); err != nil {
		_ = cleanup()
		return Candidate{}, err
	}
	return Candidate{
		Root:             root,
		ConfigDir:        configDir,
		WorkingDir:       workDir,
		UserConfigDir:    userConfigDir,
		PublishDir:       publishDir,
		TargetID:         res.ID,
		AuthEnvRefs:      authEnvRefs,
		SourceConfigHash: sourceConfigHash,
		cleanup:          cleanup,
	}, nil
}

// stage fills configDir with the merged effective config and definitions,
// applies the plan edits, and creates the neutral workDir. publishDir receives
// real-content copies of managed files (no secret redaction) with plan edits
// applied, so publication never publishes the inert placeholders from configDir.
// Any error leaves the caller responsible for removing root.
func (b Builder) stage(ctx context.Context, configDir, userConfigDir, publishDir, workDir string, plan reconcile.Plan, authEnvRefs *[]string, sourceConfigHash *[32]byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	global, err := b.Sources.Global(ctx)
	if err != nil {
		return fmt.Errorf("global layer: %w", err)
	}
	*sourceConfigHash = sha256.Sum256(global.Config)
	if err := ctx.Err(); err != nil {
		return err
	}
	cfgBytes, refs, err := buildEffectiveConfig(global.Config, b.AuthMode)
	if err != nil {
		return fmt.Errorf("merge config: %w", err)
	}
	if authEnvRefs != nil {
		*authEnvRefs = refs
	}
	if err := writeStaged(filepath.Join(configDir, stagedConfigFile), cfgBytes); err != nil {
		return err
	}
	if err := writeStaged(filepath.Join(userConfigDir, "polytoken", stagedConfigFile), cfgBytes); err != nil {
		return err
	}
	for rel, data := range global.Files {
		// Defensive: the production reader already filters at discovery, but
		// injected custom Sources must never widen the staged trees beyond the
		// allowlist (policy.InStagingAllowlist). Non-allowlisted files are
		// skipped — never staged, never a failure; when a plan references one,
		// applyPlanEdits below fails closed with the allowlist message.
		// config.yaml is likewise never staged from Files: it is the merged,
		// auth-branched Config bytes written above.
		if rel == stagedConfigFile || !policy.InStagingAllowlist(rel) {
			continue
		}
		if err := writeStaged(filepath.Join(configDir, filepath.FromSlash(rel)), data); err != nil {
			return err
		}
		if err := writeStaged(filepath.Join(userConfigDir, "polytoken", filepath.FromSlash(rel)), data); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := applyPlanEdits(configDir, plan); err != nil {
		return fmt.Errorf("apply edits: %w", err)
	}
	if err := applyPlanEdits(filepath.Join(userConfigDir, "polytoken"), plan); err != nil {
		return fmt.Errorf("apply user edits: %w", err)
	}
	// Build the publish dir: real-content config (no secret redaction) with
	// plan edits applied. The validation configDir may carry inert placeholders
	// under AuthInert; the publish dir never does.
	if err := buildPublishDir(publishDir, global, plan); err != nil {
		return fmt.Errorf("build publish dir: %w", err)
	}
	if err := os.MkdirAll(workDir, dirPerm); err != nil {
		return fmt.Errorf("create workdir: %w", err)
	}
	// Defensive: the freshly created neutral workdir must never carry a
	// .polytoken entry that could contaminate validation via discovery.
	if _, err := os.Stat(filepath.Join(workDir, ".polytoken")); !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("neutral workdir contaminated with .polytoken")
	}
	return nil
}

// applyPlanEdits translates the reconcile.FieldEdits into document.Edit calls
// and applies them to the staged config.yaml only.
func applyPlanEdits(configDir string, plan reconcile.Plan) error {
	byFile := make(map[string][]document.Edit)
	var order []string
	for _, fe := range plan.Edits {
		if fe.File != stagedConfigFile {
			return fmt.Errorf("staging: only config.yaml edits are supported")
		}
		if _, ok := byFile[fe.File]; !ok {
			order = append(order, fe.File)
		}
		byFile[fe.File] = append(byFile[fe.File], fieldToEdit(fe))
	}
	for _, file := range order {
		edits := byFile[file]
		stagedPath := filepath.Join(configDir, filepath.FromSlash(file))
		raw, err := os.ReadFile(stagedPath)
		if err != nil {
			return fmt.Errorf("read staged %s: %w", file, err)
		}
		out, err := document.EditYAML(raw, edits)
		if err != nil {
			return fmt.Errorf("edit staged %s: %w", file, err)
		}
		if err := os.WriteFile(stagedPath, out, filePerm); err != nil {
			return fmt.Errorf("write staged %s: %w", file, err)
		}
	}
	return nil
}

// buildPublishDir writes real-content copies of every managed file referenced
// by the plan into publishDir, with the plan's edits applied. Unlike the
// validation configDir (which may redact secrets under AuthInert), the publish
// dir uses AuthTransientSource semantics: real source values are retained so
// publication never clobbers live auth blocks with inert placeholders. The
// publish dir is created with restrictive permissions (0700) and is cleaned up
// with the rest of the staging root.
func buildPublishDir(publishDir string, global Layer, plan reconcile.Plan) error {
	// Collect the unique set of managed files from the plan.
	seen := map[string]bool{}
	for _, fe := range plan.Edits {
		if fe.File != stagedConfigFile {
			return fmt.Errorf("staging: only config.yaml edits are supported")
		}
		seen[fe.File] = true
	}
	// Publish global edits against the original bytes, never the validation copy.
	cfgBytes := global.Config
	for file := range seen {
		stagedPath := filepath.Join(publishDir, filepath.FromSlash(file))
		out, err := document.EditYAML(cfgBytes, editsForFile(plan, file))
		if err != nil {
			return fmt.Errorf("edit publish %s: %w", file, err)
		}
		if err := writeStaged(stagedPath, out); err != nil {
			return err
		}
	}
	return nil
}

// editsForFile collects the document.Edits for one file from the plan.
func editsForFile(plan reconcile.Plan, file string) []document.Edit {
	var out []document.Edit
	for _, fe := range plan.Edits {
		if fe.File == file {
			out = append(out, fieldToEdit(fe))
		}
	}
	return out
}

// fieldToEdit maps one reconcile.FieldEdit to one document.Edit. Exactly one
// value carrier survives; Remove wins when set.
func fieldToEdit(fe reconcile.FieldEdit) document.Edit {
	e := document.Edit{Path: fe.Path}
	switch {
	case fe.Remove:
		e.Remove = true
	case fe.Scalar != nil:
		e.Kind = document.Scalar
		e.Scalar = fe.Scalar
	case len(fe.Sequence) > 0:
		e.Kind = document.Sequence
		e.Sequence = fe.Sequence
	case fe.Enabled != nil:
		e.Kind = document.Boolean
		e.Bool = fe.Enabled
	}
	return e
}

// buildEffectiveConfig applies the auth branch to the global config and marshals
// the result. Parsing through a map
// guarantees no environment-variable secret expansion: values stay literal.
// Under AuthInert, source secrets are replaced with inert placeholders — except
// for catalog/dynamic providers, whose real auth is preserved verbatim because
// polytoken doctor needs it for its live dynamic-catalog fetch.
func buildEffectiveConfig(global []byte, mode AuthMode) ([]byte, []string, error) {
	g, err := decodeConfig(global)
	if err != nil {
		return nil, nil, fmt.Errorf("parse global: %w", err)
	}
	merged := g
	if groups, ok := merged["modelgroups"]; ok {
		parsed, err := groupMap(groups)
		if err != nil {
			return nil, nil, fmt.Errorf("global modelgroups: %w", err)
		}
		normalized := make(map[string]any, len(parsed))
		for name, leaves := range parsed {
			normalized[name] = leaves
		}
		merged["modelgroups"] = normalized
	}
	var authEnvRefs []string
	if mode == AuthInert {
		redactSecrets(merged)
		authEnvRefs = catalogAuthEnvRefs(merged)
	}
	out, err := yaml.Marshal(merged)
	if err != nil {
		return nil, nil, fmt.Errorf("marshal effective config: %w", err)
	}
	return out, authEnvRefs, nil
}

// decodeConfig parses YAML bytes into a generic map. Empty input yields an empty
// map. yaml.v3 decodes nested mappings as map[string]interface{}.
func decodeConfig(b []byte) (map[string]any, error) {
	if len(b) == 0 {
		return map[string]any{}, nil
	}
	var m map[string]any
	if err := yaml.Unmarshal(b, &m); err != nil {
		return nil, err
	}
	if m == nil {
		m = map[string]any{}
	}
	return m, nil
}

func groupMap(value any) (map[string][]any, error) {
	mapping, ok := value.(map[string]any)
	if !ok {
		return nil, errors.New("must be a mapping")
	}
	out := make(map[string][]any, len(mapping))
	for name, raw := range mapping {
		if name == "" {
			return nil, errors.New("group name must not be empty")
		}
		switch leaves := raw.(type) {
		case string:
			if leaves == "" {
				return nil, fmt.Errorf("group %q has an empty leaf", name)
			}
			out[name] = []any{leaves}
		case []any:
			for _, leaf := range leaves {
				if value, ok := leaf.(string); !ok || value == "" {
					return nil, fmt.Errorf("group %q must contain only non-empty string leaves", name)
				}
			}
			out[name] = append([]any(nil), leaves...)
		default:
			return nil, fmt.Errorf("group %q must be a string or flat sequence", name)
		}
	}
	return out, nil
}

// authValueKeys names leaf keys whose scalar values are treated as secret-bearing
// auth and redacted under AuthInert. Matching is case-insensitive on the final
// path segment.
var authValueKeys = map[string]bool{
	// "key" covers the real Polytoken provider auth shape
	// (providers.<id>.auth.key). Redacting every leaf named key is
	// deliberately broad: staging is validation-only, and over-redacting a
	// non-secret string is harmless while under-redacting leaks a credential.
	"key":           true,
	"api_key":       true,
	"api-key":       true,
	"apikey":        true,
	"token":         true,
	"secret":        true,
	"password":      true,
	"access_token":  true,
	"auth_token":    true,
	"refresh_token": true,
	"client_secret": true,
	"private_key":   true,
	"authorization": true,
	"credentials":   true,
}

// inertSecret is the schema-valid placeholder substituted for redacted secrets.
// It is a plain non-empty string, acceptable for any string-typed auth field.
const inertSecret = "inert-validation-placeholder"

// redactSecrets walks m recursively and replaces the scalar value of any
// auth-bearing key with the inert placeholder. Nested maps are descended; map
// values are updated in place.
//
// The providers map is handled specially: dynamic catalog providers are skipped
// entirely, because polytoken doctor performs a live, authenticated
// dynamic-catalog fetch for them and therefore needs their real auth. This is
// the scoped AuthTransientSource exception from the design spec, limited to just
// those providers. Every other provider and every other auth-bearing leaf is
// redacted as usual, so static providers' secrets never reach staging.
func redactSecrets(m map[string]any) {
	for k, v := range m {
		if vm, ok := v.(map[string]any); ok {
			if k == "providers" {
				redactProviders(vm)
				continue
			}
			redactSecrets(vm)
			continue
		}
		if authValueKeys[strings.ToLower(k)] {
			m[k] = inertSecret
		}
	}
}

// redactProviders redacts each provider's secret-bearing values except for
// dynamic catalog providers, whose auth is preserved verbatim for doctor.
func redactProviders(providers map[string]any) {
	for _, pv := range providers {
		pm, ok := pv.(map[string]any)
		if !ok {
			continue
		}
		if isCatalogProvider(pm) {
			continue
		}
		redactSecrets(pm)
	}
}

// isCatalogProvider reports whether a provider entry is a dynamic catalog
// provider whose models polytoken discovers via a live authenticated fetch at
// startup (and therefore during doctor).
func isCatalogProvider(pm map[string]any) bool {
	kind, ok := pm["kind"].(map[string]any)
	if !ok {
		return false
	}
	kt, ok := kind["type"].(string)
	return ok && dynamicProviderKinds[strings.ToLower(kt)]
}

// dynamicProviderKinds names provider kind.type values whose models are
// discovered via a live dynamic-catalog fetch. polytoken doctor performs an
// authenticated network call for these providers, so their auth must survive
// AuthInert redaction. Extend this set if Polytoken adds further dynamic kinds.
var dynamicProviderKinds = map[string]bool{
	"catalog": true,
}

// catalogAuthEnvRefs returns the deduplicated environment-variable names
// referenced via ${VAR} inside the auth of preserved catalog providers. The
// validator threads exactly these into the Polytoken subprocess so doctor can
// expand them. Only catalog providers' auth is scanned; redacted static
// providers contribute nothing.
func catalogAuthEnvRefs(merged map[string]any) []string {
	providers, ok := merged["providers"].(map[string]any)
	if !ok {
		return nil
	}
	var refs []string
	seen := make(map[string]bool)
	for _, pv := range providers {
		pm, ok := pv.(map[string]any)
		if !ok || !isCatalogProvider(pm) {
			continue
		}
		auth, ok := pm["auth"].(map[string]any)
		if !ok {
			continue
		}
		collectEnvRefs(auth, seen, &refs)
	}
	return refs
}

// envRefRe matches a plain ${VAR} environment reference (the form the Polytoken
// auth schema documents, e.g. ${NEURALWATT_API_KEY}).
var envRefRe = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)\}`)

// collectEnvRefs appends each ${VAR} name found in string values of v to refs,
// using seen to deduplicate across providers and fields.
func collectEnvRefs(v any, seen map[string]bool, refs *[]string) {
	switch t := v.(type) {
	case map[string]any:
		for _, val := range t {
			collectEnvRefs(val, seen, refs)
		}
	case []any:
		for _, val := range t {
			collectEnvRefs(val, seen, refs)
		}
	case string:
		for _, match := range envRefRe.FindAllStringSubmatch(t, -1) {
			if !seen[match[1]] {
				seen[match[1]] = true
				*refs = append(*refs, match[1])
			}
		}
	}
}

// FSMaterializer is the production SourceMaterializer backed by the real
// filesystem. GlobalDir is the canonical global Polytoken configuration
// directory.
type FSMaterializer struct {
	GlobalDir string
}

// Global reads the global layer from GlobalDir.
func (m FSMaterializer) Global(ctx context.Context) (Layer, error) {
	if err := ctx.Err(); err != nil {
		return Layer{}, err
	}
	if m.GlobalDir == "" {
		return Layer{}, errors.New("staging: empty global dir")
	}
	return readLayer(m.GlobalDir)
}

// readLayer reads exactly the staging read allowlist under dir: config.yaml at
// the root (returned as Config) plus every *.md file under facets/ and
// subagents/ (policy.InStagingAllowlist), keyed by forward-slash relative
// path. Directories outside the allowlist trees are never descended into and
// non-allowlisted files are never opened — a foreign or secret-bearing file
// (ephemeral runtime state, a stray watchdog.env, credentials.json, editor
// backups) can neither fail the layer read nor leak into staging, and absent
// optional facets//subagents/ directories read as empty. config.yaml must be
// a regular file: a nested file named config.yaml is outside the allowlist and
// is never read as an ordinary file either.
func readLayer(dir string) (Layer, error) {
	cfgPath := filepath.Join(dir, stagedConfigFile)
	// The layer's config.yaml must be a regular file, not a symlink that could
	// pull outside content into staging.
	if info, lerr := os.Lstat(cfgPath); lerr == nil && info.Mode()&fs.ModeSymlink != 0 {
		return Layer{}, fmt.Errorf("read config: %s is a symlink", stagedConfigFile)
	}
	cfg, err := os.ReadFile(cfgPath)
	if err != nil {
		return Layer{}, fmt.Errorf("read config: %w", err)
	}
	files := map[string][]byte{}
	err = filepath.WalkDir(dir, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			if path == dir {
				return nil
			}
			rel, rerr := filepath.Rel(dir, path)
			if rerr != nil {
				return rerr
			}
			if !policy.InStagingAllowlistTree(filepath.ToSlash(rel)) {
				return filepath.SkipDir
			}
			return nil
		}
		rel, rerr := filepath.Rel(dir, path)
		if rerr != nil {
			return rerr
		}
		relSlash := filepath.ToSlash(rel)
		// The root config.yaml is the layer's Config, never a Files entry:
		// it flows exclusively through buildEffectiveConfig (merge + auth
		// branch), so a raw copy must never overwrite the merged config.
		if relSlash == stagedConfigFile {
			return nil
		}
		if !policy.InStagingAllowlist(relSlash) {
			return nil
		}
		// Never follow a symlinked file: a benign-named link pointing outside
		// the layer would otherwise copy arbitrary outside content (possibly a
		// credential file) into the staging root. WalkDir already refuses to
		// descend into symlinked directories; skip link files the same way.
		if d.Type()&fs.ModeSymlink != 0 {
			return nil
		}
		data, rerr := os.ReadFile(path)
		if rerr != nil {
			return rerr
		}
		files[relSlash] = data
		return nil
	})
	if err != nil {
		return Layer{}, fmt.Errorf("walk %s: %w", dir, err)
	}
	return Layer{Config: cfg, Files: files}, nil
}

// writeStaged writes data to path, creating parent directories with dirPerm and
// the file with filePerm.
func writeStaged(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), dirPerm); err != nil {
		return fmt.Errorf("mkdir %s: %w", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, data, filePerm); err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	return nil
}

// newCleanup returns an idempotent remover for root.
func newCleanup(root string) func() error {
	var once sync.Once
	var firstErr error
	return func() error {
		once.Do(func() {
			firstErr = os.RemoveAll(root)
		})
		return firstErr
	}
}

// stageRoot returns the deterministic staging root path under tempRoot for the
// given target id. The coordinator serializes builds per target under an
// advisory lock, so deterministic naming is safe and lets callers verify cleanup
// on every exit path.
func stageRoot(tempRoot, id string) string {
	return filepath.Join(tempRoot, "quota-stage-"+sanitizeID(id))
}

// sanitizeID reduces a target id to filesystem-safe characters.
func sanitizeID(id string) string {
	if id == "" {
		return "default"
	}
	var b strings.Builder
	for _, r := range id {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-' || r == '_':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
	}
	s := b.String()
	if s == "" {
		return "default"
	}
	return s
}

const (
	configSubdir     = "config"
	userConfigSubdir = "user-config"
	publishSubdir    = "publish"
	workSubdir       = "work"
	stagedConfigFile = "config.yaml"
	dirPerm          = 0o700
	filePerm         = 0o600
)
