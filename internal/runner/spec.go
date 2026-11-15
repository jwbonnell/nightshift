// Package runner drives one ready spec through the sandboxed Ralph loop:
// resolution and readiness (this file, spec.go, and base.go), state and
// setup, the sandbox, the loop itself, and reporting back.
package runner

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/jwbonnell/nightshift/internal/agent"
	"github.com/jwbonnell/nightshift/internal/gitx"
	"github.com/jwbonnell/nightshift/internal/home"
)

const (
	defaultMaxIter     = 10
	defaultExtendIter  = 10
	defaultIterTimeout = 30 * time.Minute
	defaultModel       = "sonnet"
	defaultPlanner     = "opus"
	defaultReviewModel = "opus"
	defaultGateRounds  = 2
)

// Spec is one resolved, ready-to-run spec.
type Spec struct {
	Path         string // absolute path to the spec .md, under <Home>/specs/ready/
	Slug         string
	Repo         string // absolute
	Verify       string
	Model        string // Display() of ModelSel — unchanged for a bare/claude selector
	Planner      string // Display() of PlannerSel
	ModelSel     agent.Selector
	PlannerSel   agent.Selector
	MaxIter      int
	ExtendIter   int // extra iterations granted past MaxIter while green with commits; 0 = none
	IterTimeout  time.Duration
	Egress       []string
	Image        string // sbx --template for agent/plan/verify sandboxes; empty means the stock image
	Review       bool
	Lenses       []string // review lens names, in frontmatter order; empty when Review is false
	ReviewRounds int
	Accept       string // acceptance-gate command run on completion; empty = none
	GateRounds   int    // gate hand-backs before finishing with the failure recorded
	ReviewModel  string // raw selector string, as handed to Reviewer
	ReviewSel    agent.Selector
	ReviewEgress []string // extra hosts the review sandbox may reach, beyond ReviewSel's own ProviderHosts
	Created      string
	ContentHash  string
	Base         string   // requested base name
	BaseSHA      string   // resolved commit sha (filled by Run via resolveBase)
	DependsOn    []string // other spec slugs this one depends on, frontmatter order
	Owns         []string // repo-relative paths this spec may change; empty means unrestricted

	// depTips is set by resolveDepTips (via runLocked, or setup's fallback)
	// once DependsOn's tips have been resolved in the source repo: one
	// entry per DependsOn slug, same order, sha "" for a missing branch.
	depTips []depTip

	// OpencodeCfgPath/OpencodeCfg are set only when some role resolves to
	// opencode: the expanded NIGHTSHIFT_OPENCODE_CONFIG path and its
	// validated, compacted JSON content.
	OpencodeCfgPath string
	OpencodeCfg     string

	src map[string]string
}

// builtinLenses are the review lens names shipped with nightshift.
var builtinLenses = map[string]bool{
	"general":      true,
	"requirements": true,
	"quality":      true,
	"security":     true,
}

// BuiltinLensNames returns the built-in review lens names, sorted.
func BuiltinLensNames() []string {
	names := make([]string, 0, len(builtinLenses))
	for n := range builtinLenses {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// lensNameRe matches a valid lens name, built-in or custom.
var lensNameRe = regexp.MustCompile(`^[a-z][a-z0-9-]*$`)

// parseReviewSetting parses the review frontmatter/env/config value val
// into an ordered, deduplicated list of lens names: "true" means
// ["general"], "false" means no lenses (nil), and anything else is parsed
// as a comma list of lens names, each either built-in or a custom lens
// file at <homeDir>/lenses/<name>.md.
func parseReviewSetting(val, homeDir string) ([]string, error) {
	if b, err := strconv.ParseBool(val); err == nil {
		if b {
			return []string{"general"}, nil
		}
		return nil, nil
	}

	badFormat := fmt.Errorf("review %q: want true, false or a list of lenses", val)

	seen := map[string]bool{}
	var lenses []string
	for _, item := range strings.Split(val, ",") {
		name := home.Unquote(strings.TrimSpace(item))
		if name == "" {
			continue
		}
		if !lensNameRe.MatchString(name) {
			return nil, badFormat
		}
		if seen[name] {
			continue
		}
		seen[name] = true
		lenses = append(lenses, name)
	}
	if len(lenses) == 0 {
		return nil, badFormat
	}

	for _, name := range lenses {
		if builtinLenses[name] {
			continue
		}
		p := filepath.Join(home.LensesDir(homeDir), name+".md")
		if st, err := os.Stat(p); err != nil || st.IsDir() {
			return nil, fmt.Errorf("unknown review lens %q (built-in: general, requirements, quality, security; or add %s)", name, p)
		}
	}
	return lenses, nil
}

// parseDependsOn parses raw as a comma list of spec slugs: trimmed,
// unquoted, deduplicated (keeping the first occurrence's order), each
// validated with home.ValidSlug.
func parseDependsOn(raw string) ([]string, error) {
	var deps []string
	seen := map[string]bool{}
	for _, item := range strings.Split(raw, ",") {
		s := home.Unquote(strings.TrimSpace(item))
		if s == "" {
			continue
		}
		if !home.ValidSlug(s) {
			return nil, fmt.Errorf("depends_on entry %q: want a spec slug", s)
		}
		if seen[s] {
			continue
		}
		seen[s] = true
		deps = append(deps, s)
	}
	return deps, nil
}

// depTip is one depends_on entry's resolved spec/<slug> branch tip in the
// source repo: Sha is "" when the owner merged and deleted the branch.
type depTip struct {
	slug string
	sha  string
}

// resolveDepTips resolves each of sp.DependsOn's spec/<slug> branch tip in
// the source repo, read-only, in depends_on order. A missing branch
// resolves to an empty sha rather than an error — the owner may have
// merged and deleted it.
func resolveDepTips(sp *Spec) []depTip {
	tips := make([]depTip, len(sp.DependsOn))
	for i, d := range sp.DependsOn {
		sha := ""
		if out, err := gitx.Run(sp.Repo, "rev-parse", "--verify", "--quiet", "refs/heads/spec/"+d+"^{commit}"); err == nil {
			sha = strings.TrimSpace(out)
		}
		tips[i] = depTip{slug: d, sha: sha}
	}
	return tips
}

// ownsEntryOK reports whether e is a clean, relative, repo-local path:
// filepath.Clean(e) matches e with any trailing "/" stripped, it isn't
// absolute, and it has no ".." component.
func ownsEntryOK(e string) bool {
	trimmed := strings.TrimSuffix(e, "/")
	if trimmed == "" || trimmed == "." || filepath.Clean(e) != trimmed {
		return false
	}
	if strings.HasPrefix(e, "/") {
		return false
	}
	for _, part := range strings.Split(trimmed, string(filepath.Separator)) {
		if part == ".." {
			return false
		}
	}
	return true
}

// parseOwns parses raw as a comma list of repo-relative paths: trimmed,
// unquoted, deduplicated (keeping the first occurrence's order), each
// validated with ownsEntryOK.
func parseOwns(raw string) ([]string, error) {
	var owns []string
	seen := map[string]bool{}
	for _, item := range strings.Split(raw, ",") {
		e := home.Unquote(strings.TrimSpace(item))
		if e == "" {
			continue
		}
		if !ownsEntryOK(e) {
			return nil, fmt.Errorf("owns entry %q: want a clean repo-relative path", e)
		}
		if seen[e] {
			continue
		}
		seen[e] = true
		owns = append(owns, e)
	}
	return owns, nil
}

// pick implements the five-tier precedence flag > frontmatter > env >
// config > default (D3), recording which tier won in src[field].
func pick(src map[string]string, field, flagV, fmV, envV, configV, def string) string {
	switch {
	case flagV != "":
		src[field] = "flag"
		return flagV
	case fmV != "":
		src[field] = "frontmatter"
		return fmV
	case envV != "":
		src[field] = "env"
		return envV
	case configV != "":
		src[field] = "config"
		return configV
	default:
		src[field] = "default"
		return def
	}
}

// parseIterTimeout resolves iter_timeout via the frontmatter > env >
// config > default precedence (there's no flag for it) and validates the
// result as a positive Go duration. Shared by resolveSpecFile and
// Review's CLI so the two can't drift.
func parseIterTimeout(src map[string]string, fmV, envV, configV string) (time.Duration, error) {
	s := pick(src, "iter_timeout", "", fmV, envV, configV, defaultIterTimeout.String())
	d, err := time.ParseDuration(s)
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("iter_timeout %q: must be a positive Go duration (e.g. 30m)", s)
	}
	return d, nil
}

// parsePositiveInt parses s as a positive decimal integer with no
// surrounding whitespace and no overflow check, matching the reference's
// deliberately simple parser.
func parsePositiveInt(s string) (int, error) {
	if s == "" {
		return 0, errors.New("empty")
	}
	n := 0
	for _, r := range s {
		if r < '0' || r > '9' {
			return 0, errors.New("not a positive integer")
		}
		n = n*10 + int(r-'0')
	}
	if n <= 0 {
		return 0, errors.New("must be > 0")
	}
	return n, nil
}

// expandHome expands a leading "~/" using the real home directory; any
// other path is returned unchanged.
func expandHome(p string) (string, error) {
	if !strings.HasPrefix(p, "~/") {
		return p, nil
	}
	hd, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(hd, p[2:]), nil
}

// slugFromFilename returns name with whatever extension it has removed,
// regardless of the extension's case (D11.6) — e.g. "DEMO.MD" -> "DEMO".
func slugFromFilename(name string) string {
	return strings.TrimSuffix(name, filepath.Ext(name))
}

// isUnder reports whether path is strictly inside dir.
func isUnder(path, dir string) bool {
	rel, err := filepath.Rel(dir, path)
	if err != nil {
		return false
	}
	return rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// applyReadinessGate implements D2's replacement for reference §3.2.1 step
// 5: cand must resolve to somewhere inside <home>/specs/ready/.
func applyReadinessGate(homeDir, cand string) (string, error) {
	absCand, err := filepath.Abs(cand)
	if err != nil {
		return "", err
	}
	absCand = filepath.Clean(absCand)

	readyAbs, err := filepath.Abs(home.ReadyDir(homeDir))
	if err != nil {
		return "", err
	}
	readyAbs = filepath.Clean(readyAbs)
	if isUnder(absCand, readyAbs) {
		return absCand, nil
	}

	draftAbs, err := filepath.Abs(home.DraftDir(homeDir))
	if err != nil {
		return "", err
	}
	draftAbs = filepath.Clean(draftAbs)
	if isUnder(absCand, draftAbs) {
		base := filepath.Base(absCand)
		slug := slugFromFilename(base)
		return "", fmt.Errorf("%s is still in specs/draft/ — run 'nightshift ready %s' when you mean it", base, slug)
	}

	return "", fmt.Errorf("spec must live under %s (got %s)", readyAbs, absCand)
}

// locateSpec resolves opts.SpecArg to an absolute spec path and applies
// the D2 readiness gate. Name resolution order (unchanged from the
// reference): arg as given, then <ready>/arg, then <ready>/arg.md — the
// last two matched case-insensitively (D11.6).
func locateSpec(opts Options) (string, error) {
	if opts.SpecArg == "" {
		return "", errors.New("no spec given")
	}
	readyDir := home.ReadyDir(opts.Home)

	if st, err := os.Stat(opts.SpecArg); err == nil && !st.IsDir() {
		return applyReadinessGate(opts.Home, opts.SpecArg)
	}
	if p, ok := home.FindFold(readyDir, opts.SpecArg); ok {
		return applyReadinessGate(opts.Home, p)
	}
	if p, ok := home.FindFold(readyDir, opts.SpecArg+".md"); ok {
		return applyReadinessGate(opts.Home, p)
	}

	return "", fmt.Errorf("no such spec: %s (looked in %s)", opts.SpecArg, readyDir)
}

// ResolveSlug returns the slug of the ready spec specArg names, using the same
// lookup as run (no readiness side effects beyond locateSpec's own).
func ResolveSlug(homeDir, specArg string) (string, error) {
	p, err := locateSpec(Options{Home: homeDir, SpecArg: specArg})
	if err != nil {
		return "", err
	}
	return slugFromFilename(filepath.Base(p)), nil
}

// resolveSpec locates, reads, and fully validates one spec's frontmatter.
func resolveSpec(opts Options) (*Spec, error) {
	path, err := locateSpec(opts)
	if err != nil {
		return nil, err
	}
	return resolveSpecFile(opts, path)
}

// resolveSpecFile reads and fully validates one spec's frontmatter at
// path, without locating it or applying the readiness gate (lint.go
// calls this directly on a draft or ready path). Validation order
// matches the reference: repo, base NAME (not yet resolved to a sha —
// that's resolveBase, called later by the caller), verify, model,
// planner, max_iter, extend_iter, iter_timeout, review, review_model, egress, image.
func resolveSpecFile(opts Options, path string) (*Spec, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read spec %s: %w", path, err)
	}

	slug := slugFromFilename(filepath.Base(path))
	sum := sha256.Sum256(raw)
	contentHash := hex.EncodeToString(sum[:])

	fm := home.ParseFrontmatter(raw)
	fmVal := func(key string) string {
		return home.Unquote(strings.TrimSpace(fm[key]))
	}

	cfg, err := home.ParseConfig(home.ConfigPath(opts.Home))
	if err != nil {
		return nil, err
	}

	repoRaw := fmVal("repo")
	if repoRaw == "" {
		return nil, fmt.Errorf("spec %s has no 'repo:' frontmatter — add the checkout the agent should clone", slug)
	}
	expanded, err := expandHome(repoRaw)
	if err != nil {
		return nil, fmt.Errorf("repo %q: %w", repoRaw, err)
	}
	repoAbs, err := filepath.Abs(expanded)
	if err != nil {
		return nil, fmt.Errorf("repo %q: %w", repoRaw, err)
	}
	if !gitx.IsRepo(repoAbs) {
		return nil, fmt.Errorf("repo %s is not a git repository — set 'repo:' to a git checkout", repoAbs)
	}

	src := map[string]string{}
	baseName := pick(src, "base", opts.Base, fmVal("base"), os.Getenv("NIGHTSHIFT_BASE"), cfg["NIGHTSHIFT_BASE"], "")
	if baseName == "" {
		baseName = defaultBaseName(repoAbs)
		src["base"] = "default"
	}

	verifyRaw := fmVal("verify")
	if verifyRaw == "" {
		return nil, fmt.Errorf("spec %s has no 'verify:' frontmatter — add the command that must pass before any commit", slug)
	}

	model := pick(src, "model", "", fmVal("model"), os.Getenv("NIGHTSHIFT_MODEL"), cfg["NIGHTSHIFT_MODEL"], defaultModel)
	modelSel, err := agent.ParseSelector(model)
	if err != nil {
		return nil, fmt.Errorf("%s (from %s): %w", "model", src["model"], err)
	}
	planner := pick(src, "planner_model", "", fmVal("planner_model"), os.Getenv("NIGHTSHIFT_PLANNER_MODEL"), cfg["NIGHTSHIFT_PLANNER_MODEL"], defaultPlanner)
	plannerSel, err := agent.ParseSelector(planner)
	if err != nil {
		return nil, fmt.Errorf("%s (from %s): %w", "planner_model", src["planner_model"], err)
	}

	flagIter := ""
	if opts.MaxIter > 0 {
		flagIter = strconv.Itoa(opts.MaxIter)
	}
	maxIterStr := pick(src, "max_iter", flagIter, fmVal("max_iter"), os.Getenv("NIGHTSHIFT_MAX_ITER"), cfg["NIGHTSHIFT_MAX_ITER"], strconv.Itoa(defaultMaxIter))
	maxIter, err := parsePositiveInt(maxIterStr)
	if err != nil {
		return nil, fmt.Errorf("max_iter %q: %w", maxIterStr, err)
	}

	extendStr := pick(src, "extend_iter", opts.ExtendIter, fmVal("extend_iter"), os.Getenv("NIGHTSHIFT_EXTEND_ITER"), cfg["NIGHTSHIFT_EXTEND_ITER"], strconv.Itoa(defaultExtendIter))
	extendIter, err := strconv.Atoi(extendStr)
	if err != nil || extendIter < 0 || extendIter > 50 || strings.HasPrefix(extendStr, "+") {
		return nil, fmt.Errorf("extend_iter %q: want a whole number from 0 to 50", extendStr)
	}

	iterTimeout, err := parseIterTimeout(src, fmVal("iter_timeout"), os.Getenv("NIGHTSHIFT_ITER_TIMEOUT"), cfg["NIGHTSHIFT_ITER_TIMEOUT"])
	if err != nil {
		return nil, err
	}

	reviewStr := pick(src, "review", "", fmVal("review"), os.Getenv("NIGHTSHIFT_REVIEW"), cfg["NIGHTSHIFT_REVIEW"], "false")
	lenses, err := parseReviewSetting(reviewStr, opts.Home)
	if err != nil {
		return nil, err
	}
	review := len(lenses) > 0
	reviewRoundsStr := pick(src, "review_rounds", "", fmVal("review_rounds"), os.Getenv("NIGHTSHIFT_REVIEW_ROUNDS"), cfg["NIGHTSHIFT_REVIEW_ROUNDS"], "0")
	reviewRounds, err := strconv.Atoi(reviewRoundsStr)
	if err != nil || reviewRounds < 0 || reviewRounds > 5 {
		return nil, fmt.Errorf("review_rounds %q: want 0-5", reviewRoundsStr)
	}
	gateStr := pick(src, "gate_rounds", "", fmVal("gate_rounds"), os.Getenv("NIGHTSHIFT_GATE_ROUNDS"), cfg["NIGHTSHIFT_GATE_ROUNDS"], strconv.Itoa(defaultGateRounds))
	gateRounds, err := strconv.Atoi(gateStr)
	if err != nil || gateRounds < 0 || gateRounds > 5 || strings.HasPrefix(gateStr, "+") {
		return nil, fmt.Errorf("gate_rounds %q: want 0-5", gateStr)
	}
	reviewModel := pick(src, "review_model", "", fmVal("review_model"), os.Getenv("NIGHTSHIFT_REVIEW_MODEL"), cfg["NIGHTSHIFT_REVIEW_MODEL"], defaultReviewModel)
	reviewSel, err := agent.ParseSelector(reviewModel)
	if err != nil {
		return nil, fmt.Errorf("%s (from %s): %w", "review_model", src["review_model"], err)
	}
	var reviewEgress []string
	if review || reviewRounds > 0 {
		reviewEgress, err = resolveReviewEgress(os.Getenv, cfg)
		if err != nil {
			return nil, err
		}
	}

	var egress []string
	for _, item := range strings.Split(fm["egress"], ",") {
		item = home.Unquote(strings.TrimSpace(item))
		if item != "" {
			egress = append(egress, item)
		}
	}

	image := fmVal("image")
	if strings.IndexFunc(image, unicode.IsSpace) >= 0 || strings.HasPrefix(image, "-") {
		return nil, fmt.Errorf("image %q: want an image reference with no whitespace, not starting with '-'", image)
	}

	dependsOn, err := parseDependsOn(fm["depends_on"])
	if err != nil {
		return nil, err
	}
	owns, err := parseOwns(fm["owns"])
	if err != nil {
		return nil, err
	}

	var opencodeCfgPath, opencodeCfg string
	if modelSel.Agent == "opencode" || plannerSel.Agent == "opencode" || reviewSel.Agent == "opencode" {
		cfgRaw := envConfigDefault("NIGHTSHIFT_OPENCODE_CONFIG", cfg, "")
		if cfgRaw != "" {
			expanded, err := expandHome(cfgRaw)
			if err != nil {
				return nil, fmt.Errorf("NIGHTSHIFT_OPENCODE_CONFIG %q: %w", cfgRaw, err)
			}
			compact, err := agent.LoadOpencodeConfig(expanded)
			if err != nil {
				return nil, err
			}
			opencodeCfgPath = expanded
			opencodeCfg = compact
		}
	}

	return &Spec{
		Path:            path,
		Slug:            slug,
		Repo:            repoAbs,
		Verify:          verifyRaw,
		Model:           modelSel.Display(),
		Planner:         plannerSel.Display(),
		ModelSel:        modelSel,
		PlannerSel:      plannerSel,
		MaxIter:         maxIter,
		ExtendIter:      extendIter,
		IterTimeout:     iterTimeout,
		Egress:          egress,
		Image:           image,
		Review:          review,
		Lenses:          lenses,
		ReviewRounds:    reviewRounds,
		Accept:          fmVal("accept"),
		GateRounds:      gateRounds,
		ReviewModel:     reviewModel,
		ReviewSel:       reviewSel,
		ReviewEgress:    reviewEgress,
		OpencodeCfgPath: opencodeCfgPath,
		OpencodeCfg:     opencodeCfg,
		Created:         fmVal("created"),
		ContentHash:     contentHash,
		Base:            baseName,
		DependsOn:       dependsOn,
		Owns:            owns,
		src:             src,
	}, nil
}
