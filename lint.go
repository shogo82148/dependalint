package dependalint

import (
	"cmp"
	"fmt"
	"io"
	"io/fs"
	"math/bits"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/robfig/cron/v3"
	"go.yaml.in/yaml/v4"
)

// Diagnostic describes one problem in a dependabot.yml file.
type Diagnostic struct {
	Line, Column  int
	Path, Message string
}

func (d Diagnostic) String() string {
	if d.Path == "" {
		return d.Message
	}
	return d.Path + ": " + d.Message
}

type validator struct {
	diags      []Diagnostic
	registries map[string]bool
	groups     map[string]bool
	root       string
}

var ecosystems = set("apm", "bazel", "bun", "bundler", "cargo", "composer", "conda", "deno", "devcontainers", "docker", "docker-compose", "dotnet-sdk", "elm", "github-actions", "gitsubmodule", "gomod", "gradle", "helm", "julia", "maven", "mix", "nix", "npm", "nuget", "opentofu", "pip", "pre-commit", "pub", "rust-toolchain", "sbt", "swift", "terraform", "uv", "vcpkg")
var intervals = set("daily", "weekly", "monthly", "quarterly", "semiannually", "yearly", "cron")
var weekdays = set("monday", "tuesday", "wednesday", "thursday", "friday", "saturday", "sunday")
var updateKeys = set("package-ecosystem", "directory", "directories", "schedule", "allow", "assignees", "commit-message", "cooldown", "groups", "ignore", "insecure-external-code-execution", "labels", "milestone", "multi-ecosystem-group", "open-pull-requests-limit", "patterns", "exclude-patterns", "pull-request-branch-name", "rebase-strategy", "registries", "reviewers", "target-branch", "exclude-paths", "vendor", "versioning-strategy")
var timePattern = regexp.MustCompile(`^(?:[01]\d|2[0-3]):[0-5]\d$`)
var groupNamePattern = regexp.MustCompile(`[A-Za-z0-9]`)
var cronParser = cron.NewParser(cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow)
var naturalCronPattern = regexp.MustCompile(`(?i)^every\s+(?:(?:(?:day|weekday)|(?:mon(?:day)?|tue(?:sday)?|wed(?:nesday)?|thu(?:rsday)?|fri(?:day)?|sat(?:urday)?|sun(?:day)?)(?:\s+(?:and|or)\s+(?:mon(?:day)?|tue(?:sday)?|wed(?:nesday)?|thu(?:rsday)?|fri(?:day)?|sat(?:urday)?|sun(?:day)?))*)\s+at\s+(?:one|two|three|four|five|six|seven|eight|nine|ten|eleven|twelve|noon|midnight|(?:[01]?\d|2[0-3])(?::[0-5]\d)?|(?:0?[1-9]|1[0-2])(?::[0-5]\d)?\s*[ap]m)|(?:[1-9]\d*\s+)?(?:minute|hour|day|week|month)s?)$`)
var naturalCronIntervalPattern = regexp.MustCompile(`(?i)^every\s+(?:([1-9]\d*)\s+)?(minute|hour)s?$`)
var fugitLastDayPattern = regexp.MustCompile(`(?i)^(?:L|last|-([1-9]|[12]\d|3[01])-(?:L|last))$`)
var fugitWeekdayPattern = regexp.MustCompile(`(?i)^([0-7]|sun(?:day)?|mon(?:day)?|tue(?:sday)?|wed(?:nesday)?|thu(?:rsday)?|fri(?:day)?|sat(?:urday)?)(?:(?:#(?:[1-5]|-1|L|last))|(?:%[1-9]\d*(?:\+\d+)?))?$`)

// Options that only some ecosystems support, per the Dependabot options reference.
var vendorEcosystems = set("bundler", "gomod")
var versioningStrategyEcosystems = set("bundler", "cargo", "composer", "helm", "mix", "npm", "pip", "pub", "uv")
var insecureExternalCodeExecutionEcosystems = set("bundler", "mix", "pip")
var indirectDependencyEcosystems = set("bundler", "cargo", "composer", "gomod", "pip", "uv")
var semverCooldownEcosystems = set("apm", "bun", "bundler", "cargo", "composer", "conda", "deno", "dotnet-sdk", "elm", "gomod", "gradle", "julia", "maven", "mix", "npm", "nuget", "pip", "pub", "rust-toolchain", "sbt", "swift", "uv")

// Lint reads and validates a Dependabot configuration. It returns all problems it can find.
func Lint(r io.Reader) []Diagnostic {
	return LintAt(r, ".")
}

// LintAt reads and validates a Dependabot configuration, resolving directory
// and directories entries relative to root.
func LintAt(r io.Reader, rootDir string) []Diagnostic {
	var doc yaml.Node
	dec := yaml.NewDecoder(r)
	err := dec.Decode(&doc)
	if err != nil && err != io.EOF {
		return []Diagnostic{{Message: "invalid YAML: " + err.Error()}}
	}
	if err == io.EOF || len(doc.Content) == 0 {
		return []Diagnostic{{Message: "configuration is empty"}}
	}
	v := &validator{registries: map[string]bool{}, groups: map[string]bool{}, root: rootDir}
	root := deref(doc.Content[0])
	if !v.kind(root, yaml.MappingNode, "", "mapping") {
		return v.diags
	}
	v.duplicates(root, "")
	v.unknown(root, "", set("version", "updates", "registries", "multi-ecosystem-groups", "enable-beta-ecosystems"))
	version := value(root, "version")
	if version == nil {
		v.add(root, "version", "required key is missing")
	} else if version.Kind != yaml.ScalarNode || version.Tag != "!!int" || version.Value != "2" {
		v.add(version, "version", "must be the integer 2")
	}
	if regs := value(root, "registries"); regs != nil {
		v.registryDefinitions(regs)
	}
	if groups := value(root, "multi-ecosystem-groups"); groups != nil {
		v.multiGroups(groups)
	}
	if beta := value(root, "enable-beta-ecosystems"); beta != nil {
		v.boolean(beta, "enable-beta-ecosystems")
	}
	updates := value(root, "updates")
	if updates == nil {
		v.add(root, "updates", "required key is missing")
	} else if v.kind(updates, yaml.SequenceNode, "updates", "sequence") {
		if len(updates.Content) == 0 {
			v.add(updates, "updates", "must contain at least one update configuration")
		}
		for i, n := range updates.Content {
			v.update(n, fmt.Sprintf("updates[%d]", i))
		}
	}
	slices.SortStableFunc(v.diags, func(a, b Diagnostic) int {
		if a.Line != b.Line {
			return cmp.Compare(a.Line, b.Line)
		}
		return cmp.Compare(a.Column, b.Column)
	})
	return v.diags
}

func (v *validator) update(n *yaml.Node, p string) {
	n = deref(n)
	if !v.kind(n, yaml.MappingNode, p, "mapping") {
		return
	}
	v.duplicates(n, p)
	v.unknown(n, p, updateKeys)
	var eco string
	if x := v.requiredString(n, "package-ecosystem", p); x != nil {
		eco = x.Value
		if !ecosystems[eco] {
			v.add(x, p+".package-ecosystem", "unsupported ecosystem "+quote(eco))
		}
	}
	dir, dirs := value(n, "directory"), value(n, "directories")
	if dir == nil && dirs == nil {
		v.add(n, p, "one of directory or directories is required")
	}
	if dir != nil && dirs != nil {
		v.add(dirs, p+".directories", "cannot be used together with directory")
	}
	if dir != nil {
		if v.string(dir, p+".directory") {
			v.directory(dir, p+".directory", false)
		}
	}
	if dirs != nil {
		if v.stringList(dirs, p+".directories", true) {
			for i, dir := range dirs.Content {
				if d := deref(dir); d.Kind == yaml.ScalarNode && d.Tag == "!!str" {
					v.directory(dir, fmt.Sprintf("%s.directories[%d]", p, i), true)
				}
			}
		}
	}
	sched := value(n, "schedule")
	if sched == nil && value(n, "multi-ecosystem-group") == nil {
		v.add(n, p+".schedule", "required key is missing")
	} else if sched != nil {
		v.schedule(sched, p+".schedule")
	}
	for _, k := range []string{"assignees", "labels", "exclude-paths", "patterns", "exclude-patterns"} {
		if x := value(n, k); x != nil {
			v.stringList(x, p+"."+k, false)
		}
	}
	if x := value(n, "open-pull-requests-limit"); x != nil {
		v.nonNegativeInt(x, p+".open-pull-requests-limit")
	}
	if x := value(n, "milestone"); x != nil {
		v.nonNegativeInt(x, p+".milestone")
	}
	if x := value(n, "vendor"); x != nil {
		v.boolean(x, p+".vendor")
		v.supportedBy(rawValue(n, "vendor"), p+".vendor", eco, "", vendorEcosystems)
	}
	if x := value(n, "insecure-external-code-execution"); x != nil {
		v.enum(x, p+".insecure-external-code-execution", set("allow"))
		v.supportedBy(rawValue(n, "insecure-external-code-execution"), p+".insecure-external-code-execution", eco, "", insecureExternalCodeExecutionEcosystems)
	}
	if x := value(n, "rebase-strategy"); x != nil {
		v.enum(x, p+".rebase-strategy", set("auto", "disabled"))
	}
	if x := value(n, "versioning-strategy"); x != nil {
		v.enum(x, p+".versioning-strategy", set("auto", "increase", "increase-if-necessary", "lockfile-only", "widen"))
		v.supportedBy(rawValue(n, "versioning-strategy"), p+".versioning-strategy", eco, "", versioningStrategyEcosystems)
	}
	if x := value(n, "target-branch"); x != nil {
		v.string(x, p+".target-branch")
	}
	if x := value(n, "registries"); x != nil {
		v.registryRefs(x, p+".registries")
	}
	if x := value(n, "multi-ecosystem-group"); x != nil {
		if v.string(x, p+".multi-ecosystem-group") && !v.groups[x.Value] {
			v.add(x, p+".multi-ecosystem-group", "references an undefined multi-ecosystem group")
		}
		if value(n, "patterns") == nil {
			v.add(n, p+".patterns", "is required with multi-ecosystem-group")
		}
	}
	if k := keyNode(n, "reviewers"); k != nil {
		v.add(k, p+".reviewers", retiredReviewers)
	}
	if x := value(n, "commit-message"); x != nil {
		v.commitMessage(x, p+".commit-message")
		if value(n, "multi-ecosystem-group") != nil {
			v.add(keyNode(n, "commit-message"), p+".commit-message", "is not allowed with multi-ecosystem-group; set it on the multi-ecosystem group instead")
		}
	}
	if x := value(n, "pull-request-branch-name"); x != nil {
		v.branchName(x, p+".pull-request-branch-name")
	}
	if x := value(n, "cooldown"); x != nil {
		v.cooldown(x, rawValue(n, "cooldown"), p+".cooldown", eco)
	}
	if x := value(n, "allow"); x != nil {
		v.rules(x, rawValue(n, "allow"), p+".allow", eco, true)
	}
	if x := value(n, "ignore"); x != nil {
		v.rules(x, rawValue(n, "ignore"), p+".ignore", eco, false)
	}
	if x := value(n, "groups"); x != nil {
		v.updateGroups(x, p+".groups")
	}
}

func (v *validator) directory(n *yaml.Node, p string, allowGlob bool) {
	dir := deref(n).Value
	if strings.Contains(dir, "..") {
		v.add(n, p, `must not include ".."`)
		return
	}
	name := filepath.Join(v.root, filepath.FromSlash(strings.TrimPrefix(dir, "/")))
	matches := []string{name}
	if strings.ContainsAny(dir, "*?[") {
		if !allowGlob && hasUnescapedGlobMeta(dir) {
			v.add(n, p, "does not support glob patterns")
			return
		}
		segs := globSegments(dir)
		if slices.Contains(segs, "**") {
			found, err := globstarExists(v.root, segs)
			if err != nil {
				v.add(n, p, "contains an invalid glob pattern")
			} else if !found {
				v.add(n, p, "directory does not exist")
			}
			return
		}
		var err error
		matches, err = filepath.Glob(name)
		if err != nil {
			v.add(n, p, "contains an invalid glob pattern")
			return
		}
	}
	for _, match := range matches {
		if info, err := os.Stat(match); err == nil && info.IsDir() {
			return
		}
	}
	v.add(n, p, "directory does not exist")
}

func globSegments(pattern string) []string {
	var segs []string
	for _, s := range strings.Split(pattern, "/") {
		if s != "" {
			segs = append(segs, s)
		}
	}
	return segs
}

// globstarExists reports whether a directory under root matches the glob
// segments, where a "**" segment matches zero or more directories.
// filepath.Glob has no globstar support, so the tree is walked instead.
func globstarExists(root string, segs []string) (bool, error) {
	// "**/*" also matches the root directory, so it is equivalent to "**".
	if slices.Equal(segs, []string{"**", "*"}) {
		segs = []string{"**"}
	}
	for _, s := range segs {
		if _, err := path.Match(s, ""); err != nil {
			return false, err
		}
	}
	found := false
	filepath.WalkDir(root, func(name string, d fs.DirEntry, err error) error {
		if err != nil || !d.IsDir() {
			return nil
		}
		var parts []string
		if rel, _ := filepath.Rel(root, name); rel != "." {
			if d.Name() == ".git" {
				return filepath.SkipDir
			}
			parts = strings.Split(filepath.ToSlash(rel), "/")
		}
		if matchGlobSegments(segs, parts) {
			found = true
			return filepath.SkipAll
		}
		if !matchGlobPrefix(segs, parts) {
			return filepath.SkipDir
		}
		return nil
	})
	return found, nil
}

func matchGlobSegments(segs, parts []string) bool {
	if len(segs) == 0 {
		return len(parts) == 0
	}
	if segs[0] == "**" {
		for i := 0; i <= len(parts); i++ {
			if matchGlobSegments(segs[1:], parts[i:]) {
				return true
			}
		}
		return false
	}
	if len(parts) == 0 {
		return false
	}
	ok, _ := path.Match(segs[0], parts[0])
	return ok && matchGlobSegments(segs[1:], parts[1:])
}

// matchGlobPrefix reports whether a descendant of parts could still match segs.
func matchGlobPrefix(segs, parts []string) bool {
	if len(parts) == 0 {
		return true
	}
	if len(segs) == 0 {
		return false
	}
	if segs[0] == "**" {
		return true
	}
	ok, _ := path.Match(segs[0], parts[0])
	return ok && matchGlobPrefix(segs[1:], parts[1:])
}

func hasUnescapedGlobMeta(s string) bool {
	escaped := false
	for _, r := range s {
		if escaped {
			escaped = false
			continue
		}
		if r == '\\' {
			escaped = true
			continue
		}
		if r == '*' || r == '?' || r == '[' {
			return true
		}
	}
	return false
}

func (v *validator) schedule(n *yaml.Node, p string) {
	if !v.kind(n, yaml.MappingNode, p, "mapping") {
		return
	}
	n = deref(n)
	v.duplicates(n, p)
	v.unknown(n, p, set("interval", "day", "time", "timezone", "cronjob"))
	i := v.requiredString(n, "interval", p)
	if i == nil {
		return
	}
	if !intervals[i.Value] {
		v.add(i, p+".interval", "must be one of "+keys(intervals))
	}
	if d := value(n, "day"); d != nil {
		v.enum(d, p+".day", weekdays)
		if i.Value != "weekly" {
			v.add(d, p+".day", "is only valid with interval weekly")
		}
	}
	if t := value(n, "time"); t != nil {
		if v.string(t, p+".time") && !timePattern.MatchString(t.Value) {
			v.add(t, p+".time", "must use HH:MM 24-hour format")
		}
	}
	c := value(n, "cronjob")
	if i.Value == "cron" && c == nil {
		v.add(n, p+".cronjob", "is required with interval cron")
	}
	if c != nil {
		if v.string(c, p+".cronjob") {
			if message := validateCronjob(c.Value); message != "" {
				v.add(c, p+".cronjob", message)
			}
		}
		if i.Value != "cron" {
			v.add(c, p+".cronjob", "is only valid with interval cron")
		}
	}
	if z := value(n, "timezone"); z != nil {
		if v.string(z, p+".timezone") {
			if z.Value == "" || z.Value == "Local" || !validTimezone(z.Value) {
				v.add(z, p+".timezone", "must be a valid time zone database identifier")
			}
		}
	}
}

var timezones sync.Map

// validTimezone caches time.LoadLocation, which re-reads the zoneinfo
// database on every call.
func validTimezone(name string) bool {
	if ok, found := timezones.Load(name); found {
		return ok.(bool)
	}
	_, err := time.LoadLocation(name)
	timezones.Store(name, err == nil)
	return err == nil
}

func validateCronjob(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return "must be a valid cron or natural expression"
	}
	if normalized, ok := normalizeFugitCron(s); ok {
		if schedule, err := cronParser.Parse(normalized); err == nil {
			if cronScheduleRunsMoreThanDaily(schedule) {
				return "must have a minimum interval of 24 hours"
			}
			return ""
		}
	}
	if schedule, err := cronParser.Parse(s); err == nil {
		if cronScheduleRunsMoreThanDaily(schedule) {
			return "must have a minimum interval of 24 hours"
		}
		return ""
	}
	if !naturalCronPattern.MatchString(s) {
		return "must be a valid cron or natural expression"
	}
	if match := naturalCronIntervalPattern.FindStringSubmatch(s); match != nil {
		count := 1
		if match[1] != "" {
			count, _ = strconv.Atoi(match[1])
		}
		minimum := 24
		if strings.EqualFold(match[2], "minute") {
			minimum = 24 * 60
		}
		if count < minimum {
			return "must have a minimum interval of 24 hours"
		}
	}
	return ""
}

func normalizeFugitCron(s string) (string, bool) {
	specials := map[string]string{
		"@yearly": "0 0 1 1 *", "@annually": "0 0 1 1 *",
		"@monthly": "0 0 1 * *", "@weekly": "0 0 * * 0",
		"@daily": "0 0 * * *", "@midnight": "0 0 * * *", "@noon": "0 12 * * *",
	}
	if normalized, ok := specials[strings.ToLower(s)]; ok {
		return normalized, true
	}
	fields := strings.Fields(s)
	if len(fields) != 5 {
		return "", false
	}
	if fields[0] == "~" {
		fields[0] = "0"
	}
	fields[2] = strings.TrimSuffix(fields[2], "&")
	if match := fugitLastDayPattern.FindStringSubmatch(fields[2]); match != nil {
		if match[1] == "" {
			fields[2] = "28"
		} else {
			days, _ := strconv.Atoi(match[1])
			fields[2] = fmt.Sprintf("%d-28", 28-days)
		}
	}
	fields[4] = strings.TrimSuffix(fields[4], "&")
	weekdays := strings.Split(fields[4], ",")
	for index, weekday := range weekdays {
		if !strings.ContainsAny(weekday, "#%") {
			continue
		}
		match := fugitWeekdayPattern.FindStringSubmatch(weekday)
		if match == nil {
			return "", false
		}
		weekdays[index] = match[1]
	}
	fields[4] = strings.Join(weekdays, ",")
	return strings.Join(fields, " "), true
}

// cronScheduleRunsMoreThanDaily reports whether a schedule can fire twice
// within 24 hours. Minute and hour fields apply to every matching day, so
// that happens exactly when a day has more than one firing time; with a
// single time per day, consecutive runs are always whole days apart.
// Schedules that never match (such as February 30th) are not too frequent.
func cronScheduleRunsMoreThanDaily(schedule cron.Schedule) bool {
	spec, ok := schedule.(*cron.SpecSchedule)
	if !ok || spec.Next(time.Now()).IsZero() {
		return false
	}
	const starBit = 1 << 63
	return bits.OnesCount64(spec.Minute&^starBit)*bits.OnesCount64(spec.Hour&^starBit) > 1
}

func (v *validator) rules(n, at *yaml.Node, p, eco string, allow bool) {
	if !v.kind(n, yaml.SequenceNode, p, "sequence") {
		return
	}
	known := set("dependency-name", "update-types")
	if allow {
		known["dependency-type"] = true
	} else {
		known["versions"] = true
	}
	for i, x := range n.Content {
		q := fmt.Sprintf("%s[%d]", p, i)
		if !v.kind(x, yaml.MappingNode, q, "mapping") {
			continue
		}
		rule := deref(x)
		v.duplicates(rule, q)
		v.unknown(rule, q, known)
		if len(rule.Content) == 0 {
			v.add(x, q, "rule must not be empty")
		}
		for j := 0; j < len(rule.Content); j += 2 {
			k, raw := rule.Content[j].Value, rule.Content[j+1]
			z := deref(raw)
			switch k {
			case "dependency-name":
				v.string(z, q+"."+k)
			case "dependency-type":
				v.enum(z, q+"."+k, set("direct", "indirect", "all", "production", "development"))
				if z.Tag == "!!str" && z.Value == "indirect" {
					v.supportedBy(aliasOr(at, aliasOr(x, aliasOr(raw, z))), q+"."+k, eco, z.Value, indirectDependencyEcosystems)
				}
			case "versions":
				// Dependabot accepts a single version requirement as well as a list.
				if z.Kind != yaml.ScalarNode {
					v.stringList(z, q+"."+k, false)
				} else {
					v.string(z, q+"."+k)
				}
			case "update-types":
				v.enumList(z, q+"."+k, set("version-update:semver-patch", "version-update:semver-minor", "version-update:semver-major"))
			}
		}
	}
}

func (v *validator) updateGroups(n *yaml.Node, p string) {
	if !v.kind(n, yaml.MappingNode, p, "mapping") {
		return
	}
	v.duplicates(n, p)
	for i := 0; i < len(n.Content); i += 2 {
		k, x := n.Content[i], n.Content[i+1]
		q := p + "." + k.Value
		// Dependabot slugifies the identifier for branch names and PR titles
		// (e.g. "golang.org/x/" becomes "golang-org-x"), so spaces, slashes
		// and other punctuation are fine as long as something survives.
		if !groupNamePattern.MatchString(k.Value) {
			v.add(k, q, "group identifier must contain at least one letter or digit")
		}
		v.object(x, q, set("applies-to", "dependency-type", "exclude-patterns", "group-by", "patterns", "update-types"), func(key string, z *yaml.Node, r string) {
			switch key {
			case "applies-to":
				v.enum(z, r, set("version-updates", "security-updates"))
			case "dependency-type":
				v.enum(z, r, set("development", "production"))
			case "group-by":
				v.enum(z, r, set("dependency-name"))
			case "patterns", "exclude-patterns":
				v.stringList(z, r, false)
			case "update-types":
				v.enumList(z, r, set("major", "minor", "patch"))
			}
		})
	}
}

const retiredReviewers = "has been retired; use a CODEOWNERS file to request reviews instead"

func (v *validator) commitMessage(n *yaml.Node, p string) {
	v.object(n, p, set("prefix", "prefix-development", "include"), func(k string, z *yaml.Node, q string) {
		if k == "include" {
			v.enum(z, q, set("scope"))
		} else if (k == "prefix" || k == "prefix-development") && v.string(z, q) && utf8.RuneCountInString(deref(z).Value) > 50 {
			v.add(z, q, "must not exceed 50 characters")
		}
	})
}

func (v *validator) cooldown(n, at *yaml.Node, p, eco string) {
	v.object(n, p, set("default-days", "semver-major-days", "semver-minor-days", "semver-patch-days", "include", "exclude"), func(k string, z *yaml.Node, q string) {
		if k == "include" || k == "exclude" {
			v.stringList(z, q, false)
			if len(deref(z).Content) > 150 {
				v.add(z, q, "must contain at most 150 dependencies")
			}
		} else {
			v.nonNegativeInt(z, q)
			if k != "default-days" {
				v.supportedBy(aliasOr(at, z), q, eco, "", semverCooldownEcosystems)
			}
		}
	})
}
func (v *validator) branchName(n *yaml.Node, p string) {
	v.object(n, p, set("separator", "prefix", "max-length", "word-separator", "branch-name-case", "template"), func(k string, z *yaml.Node, q string) {
		switch k {
		case "separator", "word-separator":
			v.enum(z, q, set("-", "_", "/"))
		case "branch-name-case":
			v.enum(z, q, set("lowercase", "uppercase"))
		case "max-length":
			if v.integer(z, q) {
				x, err := strconv.Atoi(deref(z).Value)
				if err != nil {
					v.add(z, q, "must be a base-10 integer")
					break
				}
				if x < 20 || x > 244 {
					v.add(z, q, "must be between 20 and 244")
				}
			}
		case "prefix":
			if v.string(z, q) && utf8.RuneCountInString(deref(z).Value) > 50 {
				v.add(z, q, "must not exceed 50 characters")
			}
		case "template":
			if v.string(z, q) && utf8.RuneCountInString(deref(z).Value) > 200 {
				v.add(z, q, "must not exceed 200 characters")
			}
		}
	})
}

func (v *validator) multiGroups(n *yaml.Node) {
	if !v.kind(n, yaml.MappingNode, "multi-ecosystem-groups", "mapping") {
		return
	}
	v.duplicates(n, "multi-ecosystem-groups")
	for i := 0; i < len(n.Content); i += 2 {
		k, x := n.Content[i], n.Content[i+1]
		v.groups[k.Value] = true
		q := "multi-ecosystem-groups." + k.Value
		// open-pull-requests-limit and cooldown are undocumented for groups,
		// but Dependabot accepts them in practice.
		v.object(x, q, set("schedule", "commit-message", "pull-request-branch-name", "labels", "assignees", "milestone", "target-branch", "open-pull-requests-limit", "cooldown", "reviewers"), func(key string, z *yaml.Node, r string) {
			switch key {
			case "schedule":
				v.schedule(z, r)
			case "commit-message":
				v.commitMessage(z, r)
			case "pull-request-branch-name":
				v.branchName(z, r)
			case "labels", "assignees":
				v.stringList(z, r, false)
			case "milestone", "open-pull-requests-limit":
				v.nonNegativeInt(z, r)
			case "target-branch":
				v.string(z, r)
			case "cooldown":
				v.cooldown(z, z, r, "")
			case "reviewers":
				v.add(keyNode(x, "reviewers"), r, retiredReviewers)
			}
		})
		if deref(x).Kind == yaml.MappingNode && value(x, "schedule") == nil {
			v.add(x, q+".schedule", "required key is missing")
		}
	}
}
func (v *validator) registryDefinitions(n *yaml.Node) {
	if !v.kind(n, yaml.MappingNode, "registries", "mapping") {
		return
	}
	v.duplicates(n, "registries")
	for i := 0; i < len(n.Content); i += 2 {
		k, x := n.Content[i], n.Content[i+1]
		v.registries[k.Value] = true
		q := "registries." + k.Value
		if !v.kind(x, yaml.MappingNode, q, "mapping") {
			continue
		}
		typ := value(x, "type")
		if typ == nil {
			v.add(x, q+".type", "required key is missing")
		} else {
			v.string(typ, q+".type")
		}
		def := deref(x)
		for j := 0; j < len(def.Content); j += 2 {
			key, field := def.Content[j].Value, def.Content[j+1]
			if key == "replaces-base" {
				v.boolean(field, q+"."+key)
			} else {
				v.string(field, q+"."+key)
			}
		}
	}
}
func (v *validator) registryRefs(n *yaml.Node, p string) {
	n = deref(n)
	// registries may be the scalar "*" wildcard (use every defined registry)
	// or a sequence of registry names.
	if n.Kind != yaml.SequenceNode {
		if n.Kind != yaml.ScalarNode || n.Tag != "!!str" || n.Value != "*" {
			v.add(n, p, `must be a sequence of registry names or the "*" wildcard`)
		}
		return
	}
	for i, x := range n.Content {
		q := fmt.Sprintf("%s[%d]", p, i)
		if name := deref(x).Value; v.string(x, q) && name != "*" && !v.registries[name] {
			v.add(x, q, "references undefined registry "+quote(name))
		}
	}
}

// supportedBy reports n when eco is a known ecosystem that is not in supported.
// A non-empty val names the unsupported value rather than the option itself.
func (v *validator) supportedBy(n *yaml.Node, p, eco, val string, supported map[string]bool) {
	if !ecosystems[eco] || supported[eco] {
		return
	}
	msg := "not supported by package-ecosystem " + quote(eco)
	if val != "" {
		msg = quote(val) + " is " + msg
	}
	v.add(n, p, msg)
}

func (v *validator) object(n *yaml.Node, p string, known map[string]bool, fn func(string, *yaml.Node, string)) {
	if !v.kind(n, yaml.MappingNode, p, "mapping") {
		return
	}
	n = deref(n)
	v.duplicates(n, p)
	v.unknown(n, p, known)
	for i := 0; i < len(n.Content); i += 2 {
		k := n.Content[i].Value
		fn(k, n.Content[i+1], p+"."+k)
	}
}
func (v *validator) requiredString(n *yaml.Node, k, p string) *yaml.Node {
	x := value(n, k)
	if x == nil {
		v.add(n, p+"."+k, "required key is missing")
		return nil
	}
	if !v.string(x, p+"."+k) {
		return nil
	}
	if x.Value == "" {
		v.add(x, p+"."+k, "must not be empty")
		return nil
	}
	return x
}
func (v *validator) unknown(n *yaml.Node, p string, known map[string]bool) {
	for i := 0; i < len(n.Content); i += 2 {
		if !known[n.Content[i].Value] {
			q := n.Content[i].Value
			if p != "" {
				q = p + "." + q
			}
			v.add(n.Content[i], q, "unknown key")
		}
	}
}
func (v *validator) duplicates(n *yaml.Node, p string) {
	seen := map[string]bool{}
	for i := 0; i < len(n.Content); i += 2 {
		k := n.Content[i]
		if seen[k.Value] {
			q := k.Value
			if p != "" {
				q = p + "." + q
			}
			v.add(k, q, "duplicate key")
		}
		seen[k.Value] = true
	}
}
func (v *validator) stringList(n *yaml.Node, p string, nonempty bool) bool {
	if !v.kind(n, yaml.SequenceNode, p, "sequence") {
		return false
	}
	items := deref(n).Content
	if nonempty && len(items) == 0 {
		v.add(n, p, "must not be empty")
	}
	for i, x := range items {
		v.string(x, fmt.Sprintf("%s[%d]", p, i))
	}
	return true
}
func (v *validator) enumList(n *yaml.Node, p string, allowed map[string]bool) {
	if !v.kind(n, yaml.SequenceNode, p, "sequence") {
		return
	}
	for i, x := range deref(n).Content {
		v.enum(x, fmt.Sprintf("%s[%d]", p, i), allowed)
	}
}
func (v *validator) enum(n *yaml.Node, p string, a map[string]bool) {
	if v.string(n, p) && !a[deref(n).Value] {
		v.add(n, p, "must be one of "+keys(a))
	}
}

// string, integer, boolean and the checks built on them look through an alias
// but report at n, so a reused value is reported where it is reused.
func (v *validator) string(n *yaml.Node, p string) bool {
	if x := deref(n); x.Kind != yaml.ScalarNode || x.Tag != "!!str" {
		v.add(n, p, "must be a string")
		return false
	}
	return true
}
func (v *validator) integer(n *yaml.Node, p string) bool {
	if x := deref(n); x.Kind != yaml.ScalarNode || x.Tag != "!!int" {
		v.add(n, p, "must be an integer")
		return false
	}
	return true
}
func (v *validator) nonNegativeInt(n *yaml.Node, p string) {
	if v.integer(n, p) {
		x, err := strconv.Atoi(deref(n).Value)
		if err != nil {
			v.add(n, p, "must be a base-10 integer")
		} else if x < 0 {
			v.add(n, p, "must be a non-negative integer")
		}
	}
}
func (v *validator) boolean(n *yaml.Node, p string) {
	if x := deref(n); x.Kind != yaml.ScalarNode || x.Tag != "!!bool" {
		v.add(n, p, "must be a boolean")
	}
}
func (v *validator) kind(n *yaml.Node, k yaml.Kind, p, want string) bool {
	if deref(n).Kind != k {
		v.add(n, p, "must be a "+want)
		return false
	}
	return true
}
func (v *validator) add(n *yaml.Node, p, msg string) {
	v.diags = append(v.diags, Diagnostic{Line: n.Line, Column: n.Column, Path: p, Message: msg})
}
func value(n *yaml.Node, key string) *yaml.Node {
	return deref(rawValue(n, key))
}

// rawValue is like value but does not resolve an alias value, so diagnostics
// can point at the alias rather than at its anchor.
func rawValue(n *yaml.Node, key string) *yaml.Node {
	n = deref(n)
	for i := 0; i+1 < len(n.Content); i += 2 {
		if n.Content[i].Value == key {
			return n.Content[i+1]
		}
	}
	return nil
}

// aliasOr returns at when it is an alias, so that a diagnostic about a reused
// value points at where it is reused, and n otherwise.
func aliasOr(at, n *yaml.Node) *yaml.Node {
	if at != nil && at.Kind == yaml.AliasNode {
		return at
	}
	return n
}
func keyNode(n *yaml.Node, k string) *yaml.Node {
	n = deref(n)
	for i := 0; i+1 < len(n.Content); i += 2 {
		if n.Content[i].Value == k {
			return n.Content[i]
		}
	}
	return nil
}
func deref(n *yaml.Node) *yaml.Node {
	if n != nil && n.Kind == yaml.AliasNode {
		return n.Alias
	}
	return n
}
func set(xs ...string) map[string]bool {
	m := map[string]bool{}
	for _, x := range xs {
		m[x] = true
	}
	return m
}
func keys(m map[string]bool) string {
	a := make([]string, 0, len(m))
	for k := range m {
		a = append(a, k)
	}
	sort.Strings(a)
	return strings.Join(a, ", ")
}
func quote(s string) string { return fmt.Sprintf("%q", s) }
