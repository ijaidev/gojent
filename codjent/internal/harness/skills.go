package harness

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/ijaidev/gojent/core/tool"
)

const (
	// WorkspaceSkillsDir is the open-standard agentskills.io relative directory.
	WorkspaceSkillsDir = ".agents/skills"

	maxSkillScanEntries        = 512
	maxSkillScanBytes          = 1 << 20 // 1 MiB
	maxSkillFileBytes          = 64 << 10
	maxSkillNameChars          = 64
	maxSkillDescriptionChars   = 1024
	maxSkillCompatibilityChars = 500
)

// skillNamePattern enforces the official agentskills.io naming rules:
// lowercase alphanumeric characters and single hyphens, no leading/trailing
// hyphen and no consecutive hyphens.
var skillNamePattern = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9]|-[a-z0-9])*$`)

// SkillScope identifies whether a skill came from the workspace or user home.
type SkillScope string

// Supported skill discovery scopes.
const (
	SkillScopeWorkspace SkillScope = "workspace"
	SkillScopeUser      SkillScope = "user"
)

// Skill is one validated agentskills.io skill discovered for a session.
type Skill struct {
	Name                   string
	Description            string
	License                string
	Compatibility          string
	Metadata               map[string]string
	AllowedTools           []string
	DisableModelInvocation bool
	Scope                  SkillScope
	ResolvedDir            string
}

// SkillsConfig configures open-standard agentskills.io discovery.
type SkillsConfig struct {
	Cwd            string
	AdditionalDirs []string
	// UserHome optionally overrides os.UserHomeDir for deterministic testing.
	UserHome string
}

// SkillCatalog holds the deterministically sorted set of valid skills
// discovered for one session.
type SkillCatalog struct {
	skills []Skill
	byName map[string]Skill
}

type skillScanBudget struct {
	entries int
	bytes   int64
}

func (b *skillScanBudget) takeEntry() bool {
	if b.entries <= 0 {
		return false
	}
	b.entries--
	return true
}

func (b *skillScanBudget) takeBytes(count int64) bool {
	if count > b.bytes {
		return false
	}
	b.bytes -= count
	return true
}

// DiscoverSkills scans workspace .agents/skills (primary cwd, then sorted
// additional workspace directories) and user-global ~/.agents/skills following
// strict agentskills.io validation. Workspace skills override user-global
// skills on name collision. Malformed, oversized, non-UTF-8, or symlink-escaping
// entries are skipped without failing session setup.
func DiscoverSkills(cfg SkillsConfig) *SkillCatalog {
	budget := &skillScanBudget{entries: maxSkillScanEntries, bytes: maxSkillScanBytes}
	seen := make(map[string]struct{})
	seenDirs := make(map[string]struct{})
	var skills []Skill

	scanRoot := func(rootDir string, scope SkillScope) {
		if rootDir == "" {
			return
		}
		skillsDir, ok := containedPath([]string{rootDir}, filepath.Join(rootDir, WorkspaceSkillsDir))
		if !ok {
			return
		}
		scanSkillsDir(skillsDir, rootDir, scope, budget, seen, seenDirs, &skills)
	}

	resolvedCwd, err := resolveDir(cfg.Cwd)
	if err == nil && resolvedCwd != "" {
		scanRoot(resolvedCwd, SkillScopeWorkspace)
	}

	additionalRoots := resolveSortedUniqueDirs(cfg.AdditionalDirs, resolvedCwd)
	for _, root := range additionalRoots {
		scanRoot(root, SkillScopeWorkspace)
	}

	if userHome := resolveUserHome(cfg.UserHome); userHome != "" {
		if userSkillsDir, err := resolveDir(filepath.Join(userHome, WorkspaceSkillsDir)); err == nil {
			// User-global skills are contained strictly within ~/.agents/skills itself.
			scanSkillsDir(userSkillsDir, userSkillsDir, SkillScopeUser, budget, seen, seenDirs, &skills)
		}
	}

	slices.SortFunc(skills, func(a, b Skill) int {
		return cmp.Compare(a.Name, b.Name)
	})

	byName := make(map[string]Skill, len(skills))
	for i := range skills {
		byName[skills[i].Name] = skills[i]
	}
	return &SkillCatalog{
		skills: skills,
		byName: byName,
	}
}

func scanSkillsDir(
	skillsDir, containingRoot string,
	scope SkillScope,
	budget *skillScanBudget,
	seen, seenDirs map[string]struct{},
	out *[]Skill,
) {
	info, err := os.Stat(skillsDir)
	if err != nil || !info.IsDir() {
		return
	}
	entries, err := readSkillEntries(skillsDir, budget.entries)
	if err != nil {
		return
	}
	// Sort directory entries for deterministic budget consumption across filesystems.
	slices.SortFunc(entries, func(a, b fs.DirEntry) int {
		return cmp.Compare(a.Name(), b.Name())
	})
	for _, entry := range entries {
		if !budget.takeEntry() {
			return
		}
		if !entry.IsDir() && entry.Type()&fs.ModeSymlink == 0 {
			continue
		}
		dir, ok := containedPath([]string{containingRoot}, filepath.Join(skillsDir, entry.Name()))
		if !ok {
			continue
		}
		dirInfo, err := os.Stat(dir)
		if err != nil || !dirInfo.IsDir() {
			continue
		}
		if _, dup := seenDirs[dir]; dup {
			continue
		}
		seenDirs[dir] = struct{}{}

		skill, ok := readSkill(containingRoot, dir, entry.Name(), scope, budget)
		if !ok {
			continue
		}
		if _, dup := seen[skill.Name]; dup {
			continue
		}
		seen[skill.Name] = struct{}{}
		*out = append(*out, skill)
	}
}

func readSkillEntries(dir string, limit int) ([]fs.DirEntry, error) {
	if limit <= 0 {
		return nil, nil
	}
	file, err := os.Open(dir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()
	return file.ReadDir(limit)
}

func readSkill(containingRoot, dir, dirName string, scope SkillScope, budget *skillScanBudget) (Skill, bool) {
	skillFile, ok := containedPath([]string{containingRoot, dir}, filepath.Join(dir, "SKILL.md"))
	if !ok || !pathWithin(dir, skillFile) {
		return Skill{}, false
	}
	info, err := os.Stat(skillFile)
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxSkillFileBytes {
		return Skill{}, false
	}
	if !budget.takeEntry() || !budget.takeBytes(info.Size()) {
		return Skill{}, false
	}
	data, err := readBoundedFile(skillFile, maxSkillFileBytes)
	if err != nil {
		return Skill{}, false
	}
	parsed, ok := parseSkillFrontmatter(data)
	if !ok {
		return Skill{}, false
	}
	// agentskills.io requires frontmatter name to match the parent directory name.
	if parsed.Name != dirName {
		return Skill{}, false
	}
	parsed.Scope = scope
	parsed.ResolvedDir = dir
	return parsed, true
}

func readBoundedFile(filePath string, limit int64) ([]byte, error) {
	file, err := os.Open(filePath)
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()
	data, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, errors.New("file exceeds skill size limit")
	}
	return data, nil
}

// Skills returns a copy of all discovered skills in deterministic name order.
func (c *SkillCatalog) Skills() []Skill {
	if c == nil || len(c.skills) == 0 {
		return nil
	}
	out := make([]Skill, len(c.skills))
	for i := range c.skills {
		s := c.skills[i]
		s.AllowedTools = slices.Clone(s.AllowedTools)
		if len(s.Metadata) > 0 {
			cp := make(map[string]string, len(s.Metadata))
			for k, v := range s.Metadata {
				cp[k] = v
			}
			s.Metadata = cp
		}
		out[i] = s
	}
	return out
}

// Lookup finds one discovered skill by exact name.
func (c *SkillCatalog) Lookup(name string) (Skill, bool) {
	if c == nil {
		return Skill{}, false
	}
	skill, ok := c.byName[strings.TrimSpace(name)]
	return skill, ok
}

// FormatPromptIndex renders the deterministic Tier-1 skill catalog (name and
// description only, omitting full SKILL.md bodies and non-model-invocable
// skills) for inclusion in startup system instructions.
func (c *SkillCatalog) FormatPromptIndex() string {
	if c == nil || len(c.skills) == 0 {
		return ""
	}
	var entries []int
	for i := range c.skills {
		if c.skills[i].DisableModelInvocation {
			continue
		}
		entries = append(entries, i)
	}
	if len(entries) == 0 {
		return ""
	}
	var out strings.Builder
	out.WriteString("<available_skills>\n")
	out.WriteString("Use the read-only load_skill tool to read a skill's full instructions (or files under its references/ or assets/ directories) when a task matches its description.\n")
	for _, idx := range entries {
		s := &c.skills[idx]
		fmt.Fprintf(&out, "- %s: %s\n", s.Name, s.Description)
	}
	out.WriteString("</available_skills>")
	return out.String()
}

// LoadedSkill is the bounded content returned by LoadSkill.
type LoadedSkill struct {
	Name        string
	Resource    string
	Description string
	Content     string
}

// LoadSkill reads a discovered skill's SKILL.md body (when resource is empty or
// "SKILL.md") or a bounded UTF-8 file strictly inside that skill's references/
// or assets/ directories. Symlink escapes and path traversals fail closed.
func (c *SkillCatalog) LoadSkill(name, resource string) (LoadedSkill, error) {
	if c == nil {
		return LoadedSkill{}, errors.New("load_skill: no skills available")
	}
	name = strings.TrimSpace(name)
	skill, ok := c.Lookup(name)
	if !ok {
		return LoadedSkill{}, fmt.Errorf("load_skill: unknown skill %q", name)
	}

	resource = strings.TrimSpace(resource)
	if resource == "" || resource == "SKILL.md" {
		target, contained := containedPath([]string{skill.ResolvedDir}, filepath.Join(skill.ResolvedDir, "SKILL.md"))
		if !contained {
			return LoadedSkill{}, fmt.Errorf("load_skill: skill %q is not accessible", name)
		}
		info, err := os.Stat(target)
		if err != nil || !info.Mode().IsRegular() || info.Size() > maxSkillFileBytes {
			return LoadedSkill{}, fmt.Errorf("load_skill: skill %q exceeds size limit or is unavailable", name)
		}
		data, err := readBoundedFile(target, maxSkillFileBytes)
		if err != nil || !utf8.Valid(data) {
			return LoadedSkill{}, fmt.Errorf("load_skill: skill %q is invalid or oversized", name)
		}
		body, ok := stripFrontmatter(string(data))
		if !ok {
			return LoadedSkill{}, fmt.Errorf("load_skill: skill %q has malformed frontmatter", name)
		}
		return LoadedSkill{
			Name:        skill.Name,
			Resource:    "SKILL.md",
			Description: skill.Description,
			Content:     strings.TrimSpace(body),
		}, nil
	}

	cleanRel, err := validateSkillResourcePath(resource)
	if err != nil {
		return LoadedSkill{}, fmt.Errorf("load_skill: %w", err)
	}
	target, contained := containedPath([]string{skill.ResolvedDir}, filepath.Join(skill.ResolvedDir, filepath.FromSlash(cleanRel)))
	if !contained {
		return LoadedSkill{}, fmt.Errorf("load_skill: resource %q escapes skill directory or does not exist", resource)
	}
	info, err := os.Stat(target)
	if err != nil || !info.Mode().IsRegular() {
		return LoadedSkill{}, fmt.Errorf("load_skill: resource %q is not a regular file", resource)
	}
	if info.Size() > maxSkillFileBytes {
		return LoadedSkill{}, fmt.Errorf("load_skill: resource %q exceeds %d byte limit", resource, maxSkillFileBytes)
	}
	data, err := readBoundedFile(target, maxSkillFileBytes)
	if err != nil || !utf8.Valid(data) {
		return LoadedSkill{}, fmt.Errorf("load_skill: resource %q must be valid UTF-8 within size limit", resource)
	}
	return LoadedSkill{
		Name:        skill.Name,
		Resource:    cleanRel,
		Description: skill.Description,
		Content:     string(data),
	}, nil
}

func validateSkillResourcePath(raw string) (string, error) {
	if strings.ContainsRune(raw, '\\') || strings.HasPrefix(raw, "/") || filepath.IsAbs(raw) {
		return "", fmt.Errorf("resource path %q must be a relative path under references/ or assets/", raw)
	}
	cleaned := path.Clean(raw)
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return "", fmt.Errorf("resource path %q must not traverse outside the skill directory", raw)
	}
	if !strings.HasPrefix(cleaned, "references/") && !strings.HasPrefix(cleaned, "assets/") {
		return "", fmt.Errorf("resource path %q must be under references/ or assets/", raw)
	}
	return cleaned, nil
}

// LoadSkillInput defines parameters for the read-only load_skill tool.
type LoadSkillInput struct {
	Name     string `json:"name" description:"Name of the discovered skill to load"`
	Resource string `json:"resource,omitempty" description:"Optional relative file path under references/ or assets/ within the skill directory (defaults to SKILL.md)"`
}

// LoadSkillOutput is the result returned by load_skill.
type LoadSkillOutput struct {
	Name        string `json:"name"`
	Resource    string `json:"resource"`
	Description string `json:"description,omitempty"`
	Content     string `json:"content"`
}

// NewLoadSkillTool constructs the read-only load_skill tool backed by catalog.
func NewLoadSkillTool(catalog *SkillCatalog) (tool.Tool, error) {
	return tool.New(tool.Config[LoadSkillInput, LoadSkillOutput]{
		ID:          "load_skill",
		Description: "Load a discovered Agent Skill's full SKILL.md instructions or a file from its references/ or assets/ directory.",
		Annotations: tool.Annotations{ReadOnly: true},
		Execute: func(_ context.Context, in LoadSkillInput) (LoadSkillOutput, error) {
			loaded, err := catalog.LoadSkill(in.Name, in.Resource)
			if err != nil {
				return LoadSkillOutput{}, err
			}
			return LoadSkillOutput(loaded), nil
		},
	})
}

// ExpandSkillPrompt detects explicit `$<skill-name>` invocations in prompt
// matching discovered skills in catalog and appends their bounded SKILL.md
// instructions to the user turn (preserving system-instruction prefix
// stability). Unrecognized `$tokens` pass through unmodified.
func ExpandSkillPrompt(prompt string, catalog *SkillCatalog) (expanded string, matched []string) {
	if catalog == nil || len(catalog.byName) == 0 || !strings.ContainsRune(prompt, '$') {
		return prompt, nil
	}
	names := extractSkillInvocations(prompt)
	if len(names) == 0 {
		return prompt, nil
	}

	var sections []string
	seen := make(map[string]struct{}, len(names))
	for _, name := range names {
		if _, dup := seen[name]; dup {
			continue
		}
		if _, ok := catalog.Lookup(name); !ok {
			continue
		}
		loaded, err := catalog.LoadSkill(name, "")
		if err != nil || loaded.Content == "" {
			continue
		}
		seen[name] = struct{}{}
		matched = append(matched, name)
		sections = append(sections, fmt.Sprintf("<skill name=%q>\n%s\n</skill>", loaded.Name, loaded.Content))
	}
	if len(sections) == 0 {
		return prompt, nil
	}
	return prompt + "\n\n" + strings.Join(sections, "\n\n"), matched
}

func extractSkillInvocations(text string) []string {
	var names []string
	for i := 0; i < len(text); i++ {
		if text[i] != '$' {
			continue
		}
		if i > 0 {
			prev, _ := utf8.DecodeLastRuneInString(text[:i])
			if !unicode.IsSpace(prev) && !strings.ContainsRune("([{\"'", prev) {
				continue
			}
		}
		start := i + 1
		end := start
		for end < len(text) {
			b := text[end]
			if (b >= 'a' && b <= 'z') || (b >= '0' && b <= '9') || b == '-' {
				end++
				continue
			}
			break
		}
		if end == start {
			continue
		}
		if end < len(text) {
			next, _ := utf8.DecodeRuneInString(text[end:])
			if unicode.IsLetter(next) || unicode.IsDigit(next) || next == '_' {
				continue
			}
		}
		candidate := text[start:end]
		if len(candidate) <= maxSkillNameChars && skillNamePattern.MatchString(candidate) {
			names = append(names, candidate)
		}
		i = end - 1
	}
	return names
}

func parseSkillFrontmatter(data []byte) (Skill, bool) {
	if !utf8.Valid(data) {
		return Skill{}, false
	}
	lines := strings.Split(string(data), "\n")
	if len(lines) == 0 || strings.TrimRight(lines[0], "\r") != "---" {
		return Skill{}, false
	}
	closing := -1
	for index := 1; index < len(lines); index++ {
		if strings.TrimRight(lines[index], "\r") == "---" {
			closing = index
			break
		}
	}
	if closing == -1 {
		return Skill{}, false
	}

	var (
		skill          Skill
		sawName        bool
		sawDescription bool
	)
	header := lines[1:closing]
	for index := 0; index < len(header); index++ {
		line := strings.TrimRight(header[index], "\r")
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if strings.HasPrefix(line, " ") || strings.HasPrefix(line, "\t") {
			continue
		}
		key, raw, ok := strings.Cut(trimmed, ":")
		if !ok {
			continue
		}
		key = strings.TrimSpace(key)
		switch key {
		case "name":
			if sawName {
				return Skill{}, false
			}
			sawName = true
			value, valid := yamlScalar(raw)
			if !valid || value == "" || utf8.RuneCountInString(value) > maxSkillNameChars ||
				!skillNamePattern.MatchString(value) {
				return Skill{}, false
			}
			skill.Name = value
		case "description":
			if sawDescription {
				return Skill{}, false
			}
			sawDescription = true
			value, consumed, valid := yamlBlockOrScalar(header, index, raw)
			if !valid || value == "" || utf8.RuneCountInString(value) > maxSkillDescriptionChars {
				return Skill{}, false
			}
			skill.Description = value
			index += consumed
		case "license":
			if value, valid := yamlScalar(raw); valid {
				skill.License = value
			}
		case "compatibility":
			value, consumed, valid := yamlBlockOrScalar(header, index, raw)
			if !valid || utf8.RuneCountInString(value) > maxSkillCompatibilityChars {
				return Skill{}, false
			}
			skill.Compatibility = value
			index += consumed
		case "metadata":
			meta, consumed := yamlStringMap(header, index)
			if len(meta) > 0 {
				skill.Metadata = meta
			}
			index += consumed
		case "allowed-tools":
			tools, consumed := yamlAllowedTools(header, index, raw)
			if len(tools) > 0 {
				skill.AllowedTools = tools
			}
			index += consumed
		case "disable-model-invocation":
			if value, valid := yamlScalar(raw); valid {
				switch strings.ToLower(value) {
				case "true":
					skill.DisableModelInvocation = true
				case "false":
					skill.DisableModelInvocation = false
				default:
					return Skill{}, false
				}
			}
		}
	}
	if skill.Name == "" || skill.Description == "" {
		return Skill{}, false
	}
	return skill, true
}

func stripFrontmatter(text string) (string, bool) {
	lines := strings.Split(text, "\n")
	if len(lines) == 0 || strings.TrimRight(lines[0], "\r") != "---" {
		return "", false
	}
	for index := 1; index < len(lines); index++ {
		if strings.TrimRight(lines[index], "\r") == "---" {
			return strings.Join(lines[index+1:], "\n"), true
		}
	}
	return "", false
}

func yamlBlockOrScalar(lines []string, index int, raw string) (value string, consumed int, ok bool) {
	trimmed := strings.TrimSpace(raw)
	switch trimmed {
	case "|", "|-", "|+", ">", ">-", ">+":
		style := trimmed[0]
		var block []string
		baseIndent := -1
		next := index + 1
		for ; next < len(lines); next++ {
			line := strings.TrimRight(lines[next], "\r")
			if strings.TrimSpace(line) == "" {
				block = append(block, "")
				continue
			}
			indent := len(line) - len(strings.TrimLeft(line, " "))
			if indent == 0 || strings.HasPrefix(line, "\t") {
				break
			}
			if baseIndent == -1 {
				baseIndent = indent
			}
			if indent < baseIndent {
				break
			}
			block = append(block, line[baseIndent:])
		}
		for len(block) > 0 && strings.TrimSpace(block[len(block)-1]) == "" {
			block = block[:len(block)-1]
		}
		var text string
		if style == '|' {
			text = strings.Join(block, "\n")
		} else {
			text = strings.Join(nonEmptyLines(block), " ")
		}
		text = strings.TrimSpace(text)
		if text == "" {
			return "", 0, false
		}
		return text, next - index - 1, true
	default:
		if strings.HasPrefix(trimmed, "|") || strings.HasPrefix(trimmed, ">") {
			return "", 0, false
		}
		scalar, valid := yamlScalar(raw)
		if !valid || scalar == "" {
			return "", 0, false
		}
		return scalar, 0, true
	}
}

func yamlStringMap(lines []string, index int) (values map[string]string, consumed int) {
	values = make(map[string]string)
	next := index + 1
	for ; next < len(lines); next++ {
		line := strings.TrimRight(lines[next], "\r")
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if !strings.HasPrefix(line, " ") && !strings.HasPrefix(line, "\t") {
			break
		}
		k, raw, ok := strings.Cut(trimmed, ":")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		if v, valid := yamlScalar(raw); valid && k != "" {
			values[k] = v
		}
	}
	return values, next - index - 1
}

func yamlAllowedTools(lines []string, index int, raw string) (tools []string, consumed int) {
	trimmed := strings.TrimSpace(raw)
	if trimmed != "" {
		if scalar, valid := yamlScalar(raw); valid {
			return strings.Fields(scalar), 0
		}
		return nil, 0
	}
	next := index + 1
	for ; next < len(lines); next++ {
		line := strings.TrimRight(lines[next], "\r")
		item := strings.TrimSpace(line)
		if item == "" || strings.HasPrefix(item, "#") {
			continue
		}
		if !strings.HasPrefix(line, " ") && !strings.HasPrefix(line, "\t") {
			break
		}
		if strings.HasPrefix(item, "- ") {
			if val, valid := yamlScalar(item[2:]); valid && val != "" {
				tools = append(tools, val)
			}
		}
	}
	return tools, next - index - 1
}

func nonEmptyLines(lines []string) []string {
	result := make([]string, 0, len(lines))
	for _, line := range lines {
		if strings.TrimSpace(line) != "" {
			result = append(result, line)
		}
	}
	return result
}

func yamlScalar(raw string) (string, bool) {
	value := strings.TrimSpace(raw)
	if value == "" {
		return "", false
	}
	if len(value) >= 2 {
		switch {
		case value[0] == '"' && value[len(value)-1] == '"':
			if unquoted, err := strconv.Unquote(value); err == nil {
				return unquoted, true
			}
			return strings.ReplaceAll(value[1:len(value)-1], `\"`, `"`), true
		case value[0] == '\'' && value[len(value)-1] == '\'':
			return strings.ReplaceAll(value[1:len(value)-1], "''", "'"), true
		}
	}
	return value, true
}
