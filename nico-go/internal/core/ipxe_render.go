package core

// Port of Core's iPXE template renderer, crates/ipxe-renderer/src/lib.rs
// (DefaultIpxeScriptRenderer). The template data is the embedded, byte-identical
// copy of crates/ipxe-renderer/templates.yaml; the static menu template body is
// a byte-identical copy of pxe/ipxe/local/embed.ipxe. Both copies are pinned by
// tests in ipxe_render_test.go.

import (
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"fmt"
	"sort"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"
)

//go:embed ipxe_templates.yaml
var ipxeTemplatesYAML string

// ipxeStaticMenuTemplateID is STATIC_IPXE_MENU_TEMPLATE_ID.
const ipxeStaticMenuTemplateID = "c816a939-0993-5ebf-82dd-5227ad215703"

// Cache strategies, numbered as the caller maps them from JSON
// (IpxeTemplateArtifactCacheStrategy).
const (
	ipxeCacheAsNeeded = 0 // prefer cached_url, fall back to url (default)
	ipxeLocalOnly     = 1 // url is site-local: use it directly
	ipxeCachedOnly    = 2 // cached_url required, error if absent
	ipxeRemoteOnly    = 3 // always the remote url
)

// ipxeTemplateParameter is IpxeTemplateParameter.
type ipxeTemplateParameter struct{ Name, Value string }

// ipxeTemplateArtifact is IpxeTemplateArtifact.
type ipxeTemplateArtifact struct {
	Name, URL                           string
	SHA, AuthType, AuthToken, CachedURL *string
	CacheStrategy                       int
}

// ipxeScript is IpxeScript. TemplateID is the Rust field ipxe_template_id.
type ipxeScript struct {
	Name        string
	Description *string
	Hash        string
	TenantID    *string
	TemplateID  string
	Parameters  []ipxeTemplateParameter
	Artifacts   []ipxeTemplateArtifact
}

// ipxeTemplate is IpxeTemplate. Public is visibility == public; the Rust
// default (key absent) is internal.
type ipxeTemplate struct {
	ID                string
	Name              string
	Description       string
	Template          string
	ReservedParams    []string
	RequiredParams    []string
	RequiredArtifacts []string
	Public            bool
}

// ipxeErrorKind names an IpxeScriptError variant.
type ipxeErrorKind int

const (
	ipxeErrTemplateNotFound ipxeErrorKind = iota
	ipxeErrReservedParameterFound
	ipxeErrRequiredParameterMissing
	ipxeErrExtraParametersNotSupported
	ipxeErrHashMismatch
	ipxeErrArtifactNotFound
	ipxeErrMissingReservedParameter
	ipxeErrUnexpectedReservedParameter
	ipxeErrUnreplacedPlaceholders
	ipxeErrCachedOnlyNotCached
	// ipxeErrInvalidInput has no Rust counterpart: it reports input the Rust
	// types cannot represent (a cache strategy outside 0..3).
	ipxeErrInvalidInput
)

// ipxeScriptError is IpxeScriptError. Error() is the Rust Display text.
type ipxeScriptError struct {
	Kind ipxeErrorKind
	Text string
}

func (e *ipxeScriptError) Error() string { return e.Text }

func ipxeNewError(kind ipxeErrorKind, detail string) *ipxeScriptError {
	var text string
	switch kind {
	case ipxeErrTemplateNotFound:
		text = "template not found: " + detail
	case ipxeErrReservedParameterFound:
		text = "reserved parameter found in OS definition: " + detail
	case ipxeErrRequiredParameterMissing:
		text = "required parameter missing or empty: " + detail
	case ipxeErrExtraParametersNotSupported:
		text = "optional parameters provided but {{extra}} not in template"
	case ipxeErrArtifactNotFound:
		text = "artifact not found: " + detail
	case ipxeErrMissingReservedParameter:
		text = "missing reserved parameter: " + detail
	case ipxeErrUnexpectedReservedParameter:
		text = "unexpected reserved parameter: " + detail
	case ipxeErrUnreplacedPlaceholders:
		text = "unreplaced placeholders found: " + detail
	case ipxeErrCachedOnlyNotCached:
		text = "artifact '" + detail + "' has cache_strategy CachedOnly but no cached_url is available"
	default:
		text = detail
	}
	return &ipxeScriptError{Kind: kind, Text: text}
}

// ipxeRenderer is DefaultIpxeScriptRenderer. Rust keeps the templates in a
// HashMap keyed by name; here they stay in file order, and the loader rejects
// duplicate names and ids, so lookups cannot depend on map order.
type ipxeRenderer struct {
	templates []ipxeTemplate
}

var ipxeDefaultRendererOnce = sync.OnceValues(func() (*ipxeRenderer, error) {
	return ipxeNewRenderer(ipxeTemplatesYAML)
})

// ipxeDefaultRenderer is DefaultIpxeScriptRenderer::new(). Like the Rust
// constructor it panics when the embedded template data does not parse.
func ipxeDefaultRenderer() *ipxeRenderer {
	renderer, err := ipxeDefaultRendererOnce()
	if err != nil {
		panic("ipxe: embedded ipxe_templates.yaml is not usable: " + err.Error())
	}
	return renderer
}

// ipxeNewRenderer builds a renderer from templates.yaml text, replacing the
// static menu template's body with the embedded menu script as
// DefaultIpxeScriptRenderer::new does.
func ipxeNewRenderer(yamlText string) (*ipxeRenderer, error) {
	templates, err := ipxeParseTemplatesYAML(yamlText)
	if err != nil {
		return nil, err
	}
	seenID := map[string]bool{}
	seenName := map[string]bool{}
	for i := range templates {
		t := &templates[i]
		if seenID[t.ID] {
			return nil, fmt.Errorf("ipxe templates: duplicate template id %q", t.ID)
		}
		if seenName[t.Name] {
			return nil, fmt.Errorf("ipxe templates: duplicate template name %q", t.Name)
		}
		seenID[t.ID] = true
		seenName[t.Name] = true
		if t.ID == ipxeStaticMenuTemplateID {
			t.Template = ipxeStaticMenuTemplate
		}
	}
	return &ipxeRenderer{templates: templates}, nil
}

// ipxeTemplateReservedParams is get_template_by_id(id).reserved_params; ok is
// false when the template does not exist.
func ipxeTemplateReservedParams(templateID string) (params []string, ok bool) {
	t := ipxeDefaultRenderer().templateByID(templateID)
	if t == nil {
		return nil, false
	}
	return append([]string{}, t.ReservedParams...), true
}

// ipxeRender is DefaultIpxeScriptRenderer::render(script, reserved).
func ipxeRender(script *ipxeScript, reserved []ipxeTemplateParameter) (string, error) {
	return ipxeDefaultRenderer().render(script, reserved)
}

// templateByID is get_template_by_id.
func (r *ipxeRenderer) templateByID(id string) *ipxeTemplate {
	for i := range r.templates {
		if r.templates[i].ID == id {
			return &r.templates[i]
		}
	}
	return nil
}

// templateByName is get_template_by_name.
func (r *ipxeRenderer) templateByName(name string) *ipxeTemplate {
	for i := range r.templates {
		if r.templates[i].Name == name {
			return &r.templates[i]
		}
	}
	return nil
}

// ipxeResolveArtifactURL is resolve_artifact_url.
func ipxeResolveArtifactURL(artifact *ipxeTemplateArtifact) (string, error) {
	switch artifact.CacheStrategy {
	case ipxeRemoteOnly, ipxeLocalOnly:
		return artifact.URL, nil
	case ipxeCachedOnly:
		if artifact.CachedURL == nil {
			return "", ipxeNewError(ipxeErrCachedOnlyNotCached, artifact.Name)
		}
		return *artifact.CachedURL, nil
	case ipxeCacheAsNeeded:
		if artifact.CachedURL != nil {
			return *artifact.CachedURL, nil
		}
		return artifact.URL, nil
	default:
		return "", ipxeNewError(ipxeErrInvalidInput, fmt.Sprintf(
			"artifact '%s' has unknown cache strategy %d", artifact.Name, artifact.CacheStrategy))
	}
}

// ipxeConsumption is the Rust consumption_map (HashMap<String, Vec<String>>).
// Keys are remembered in first-insertion order so the placeholder pass is
// deterministic; Rust walks its HashMap in arbitrary order there.
type ipxeConsumption struct {
	keys   []string
	values map[string][]string
}

func (c *ipxeConsumption) push(key, value string) {
	if _, ok := c.values[key]; !ok {
		c.keys = append(c.keys, key)
	}
	c.values[key] = append(c.values[key], value)
}

func (c *ipxeConsumption) set(key string, values []string) {
	if _, ok := c.values[key]; !ok {
		c.keys = append(c.keys, key)
	}
	c.values[key] = values
}

// render is IpxeScriptRenderer::render.
func (r *ipxeRenderer) render(script *ipxeScript, reserved []ipxeTemplateParameter) (string, error) {
	// Validate first.
	if err := r.validate(script); err != nil {
		return "", err
	}

	template := r.templateByID(script.TemplateID)
	if template == nil {
		return "", ipxeNewError(ipxeErrTemplateNotFound, script.TemplateID)
	}

	// Reserved parameters must match the template's exactly.
	if err := ipxeValidateReservedParams(reserved, template); err != nil {
		return "", err
	}

	consumption := &ipxeConsumption{values: map[string][]string{}}
	consumedParams := map[int]bool{}
	consumedArtifacts := map[int]bool{}

	// Step 1: consume parameters for required_params, in order, with
	// duplicates, case-insensitively. Empty values are never consumed.
	for _, requiredName := range template.RequiredParams {
		requiredLower := ipxeToLower(requiredName)
		for idx := range script.Parameters {
			param := &script.Parameters[idx]
			if ipxeToLower(param.Name) == requiredLower && !consumedParams[idx] && param.Value != "" {
				consumption.push(requiredLower, param.Value)
				consumedParams[idx] = true
				break
			}
		}
	}

	// Step 2: consume artifacts for required_artifacts the same way.
	for _, requiredName := range template.RequiredArtifacts {
		requiredLower := ipxeToLower(requiredName)
		for idx := range script.Artifacts {
			artifact := &script.Artifacts[idx]
			if ipxeToLower(artifact.Name) == requiredLower && !consumedArtifacts[idx] {
				url, err := ipxeResolveArtifactURL(artifact)
				if err != nil {
					return "", err
				}
				consumption.push(requiredLower, url)
				consumedArtifacts[idx] = true
				break
			}
		}
	}

	// Step 3: add reserved parameters (first provided match per reserved name).
	for _, reservedName := range template.ReservedParams {
		reservedLower := ipxeToLower(reservedName)
		for i := range reserved {
			if ipxeToLower(reserved[i].Name) == reservedLower {
				consumption.push(reservedLower, reserved[i].Value)
				break
			}
		}
	}

	// Built-in host Scout scripts: the last non-empty exact `pxe_uri`
	// parameter becomes the fallback command; every `pxe_uri` is consumed.
	if (template.Name == "discovery-scout-aarch64" || template.Name == "discovery-scout-x86_64") &&
		strings.Contains(template.Template, "{{scout_pxe_fallback}}") {
		fallbackCommand := ""
		for idx := range script.Parameters {
			param := &script.Parameters[idx]
			if param.Name == "pxe_uri" {
				consumedParams[idx] = true
				if param.Value != "" {
					fallbackCommand = "set scout-pxe-argument pxe_uri=" + param.Value + " ||"
				}
			}
		}
		consumption.set("scout_pxe_fallback", []string{fallbackCommand})
	}

	// Step 4: replace placeholders (lowercase keys). Each value replaces the
	// first remaining occurrence of its placeholder.
	result := template.Template
	for _, nameLower := range consumption.keys {
		placeholder := "{{" + nameLower + "}}"
		for _, value := range consumption.values[nameLower] {
			if pos := strings.Index(result, placeholder); pos >= 0 {
				result = result[:pos] + value + result[pos+len(placeholder):]
			}
		}
	}

	// Step 5: {{extra}} takes every unconsumed, non-empty parameter, with the
	// original case of its name.
	if strings.Contains(result, "{{extra}}") {
		extra := []string{}
		for idx := range script.Parameters {
			param := &script.Parameters[idx]
			if !consumedParams[idx] && param.Value != "" {
				extra = append(extra, param.Name+"="+param.Value)
			}
		}
		result = strings.ReplaceAll(result, "{{extra}}", strings.Join(extra, " "))
	}

	// Collapse runs of spaces.
	for strings.Contains(result, "  ") {
		result = strings.ReplaceAll(result, "  ", " ")
	}

	// Trim trailing whitespace from each line.
	lines := ipxeLines(result)
	for i := range lines {
		lines[i] = ipxeTrimEnd(lines[i])
	}
	result = strings.Join(lines, "\n")

	if err := ipxeCheckUnreplacedPlaceholders(result); err != nil {
		return "", err
	}
	return result, nil
}

// validate is IpxeScriptRenderer::validate.
func (r *ipxeRenderer) validate(script *ipxeScript) error {
	template := r.templateByID(script.TemplateID)
	if template == nil {
		return ipxeNewError(ipxeErrTemplateNotFound, script.TemplateID)
	}

	// "extra" is globally reserved for the {{extra}} placeholder.
	for i := range script.Parameters {
		name := script.Parameters[i].Name
		if ipxeToLower(name) == "extra" {
			return ipxeNewError(ipxeErrReservedParameterFound,
				"'"+name+"' (normalized to 'extra' which is globally reserved for {{extra}} placeholder)")
		}
	}
	for i := range script.Artifacts {
		name := script.Artifacts[i].Name
		if ipxeToLower(name) == "extra" {
			return ipxeNewError(ipxeErrReservedParameterFound,
				"'"+name+"' (normalized to 'extra' which is globally reserved, cannot be used as artifact name)")
		}
	}

	// Template-specific reserved parameters may not appear in the definition.
	for i := range script.Parameters {
		paramLower := ipxeToLower(script.Parameters[i].Name)
		for _, reservedName := range template.ReservedParams {
			if paramLower == ipxeToLower(reservedName) {
				return ipxeNewError(ipxeErrReservedParameterFound, script.Parameters[i].Name)
			}
		}
	}

	// Required parameters, counted per lowercase name. Rust iterates a HashMap
	// here, so with several names short it reports an arbitrary one; this
	// reports the first in template order.
	paramNames, paramCounts := ipxeCountNames(template.RequiredParams)
	for _, requiredLower := range paramNames {
		requiredCount := paramCounts[requiredLower]
		available := 0
		for i := range script.Parameters {
			if ipxeToLower(script.Parameters[i].Name) == requiredLower && script.Parameters[i].Value != "" {
				available++
			}
		}
		// Artifacts of the same name count towards a required parameter.
		for i := range script.Artifacts {
			if ipxeToLower(script.Artifacts[i].Name) == requiredLower {
				available++
			}
		}
		if available < requiredCount {
			return ipxeNewError(ipxeErrRequiredParameterMissing, fmt.Sprintf(
				"%s (need %d occurrences, have %d)", requiredLower, requiredCount, available))
		}
	}

	// Required artifacts, counted per lowercase name; an empty url does not count.
	artifactNames, artifactCounts := ipxeCountNames(template.RequiredArtifacts)
	for _, requiredLower := range artifactNames {
		requiredCount := artifactCounts[requiredLower]
		available := 0
		for i := range script.Artifacts {
			if ipxeToLower(script.Artifacts[i].Name) == requiredLower && script.Artifacts[i].URL != "" {
				available++
			}
		}
		if available < requiredCount {
			return ipxeNewError(ipxeErrArtifactNotFound, fmt.Sprintf(
				"%s (need %d occurrences, have %d)", requiredLower, requiredCount, available))
		}
	}

	// Optional parameters need {{extra}} in the template.
	used := map[string]bool{}
	for _, name := range template.RequiredParams {
		used[ipxeToLower(name)] = true
	}
	for _, name := range template.ReservedParams {
		used[ipxeToLower(name)] = true
	}
	hasExtraParams := false
	for i := range script.Parameters {
		if !used[ipxeToLower(script.Parameters[i].Name)] {
			hasExtraParams = true
			break
		}
	}
	if hasExtraParams && !strings.Contains(template.Template, "{{extra}}") {
		return ipxeNewError(ipxeErrExtraParametersNotSupported, "")
	}

	// Hash check.
	computed := ipxeScriptHash(script)
	if computed != script.Hash {
		return &ipxeScriptError{
			Kind: ipxeErrHashMismatch,
			Text: "hash mismatch: expected " + script.Hash + ", got " + computed,
		}
	}
	return nil
}

// ipxeCountNames counts occurrences of each lowercased name, returning the
// distinct names in first-occurrence order.
func ipxeCountNames(names []string) ([]string, map[string]int) {
	order := []string{}
	counts := map[string]int{}
	for _, name := range names {
		key := ipxeToLower(name)
		if counts[key] == 0 {
			order = append(order, key)
		}
		counts[key]++
	}
	return order, counts
}

// ipxeScriptHash is IpxeScriptRenderer::hash: hex SHA-256 over the lowercased
// template id, then parameters sorted by (lowercase name, value) as lowercase
// name + value, then artifacts sorted by (lowercase name, url) as lowercase
// name + url + sha + auth_type + auth_token (absent fields contribute
// nothing). There are no separators. cache_strategy, cached_url and the hash
// field are excluded.
func ipxeScriptHash(script *ipxeScript) string {
	hasher := sha256.New()
	hasher.Write([]byte(ipxeToLower(script.TemplateID)))

	params := append([]ipxeTemplateParameter{}, script.Parameters...)
	sort.SliceStable(params, func(i, j int) bool {
		a, b := ipxeToLower(params[i].Name), ipxeToLower(params[j].Name)
		if a != b {
			return a < b
		}
		return params[i].Value < params[j].Value
	})
	for i := range params {
		hasher.Write([]byte(ipxeToLower(params[i].Name)))
		hasher.Write([]byte(params[i].Value))
	}

	artifacts := append([]ipxeTemplateArtifact{}, script.Artifacts...)
	sort.SliceStable(artifacts, func(i, j int) bool {
		a, b := ipxeToLower(artifacts[i].Name), ipxeToLower(artifacts[j].Name)
		if a != b {
			return a < b
		}
		return artifacts[i].URL < artifacts[j].URL
	})
	for i := range artifacts {
		artifact := &artifacts[i]
		hasher.Write([]byte(ipxeToLower(artifact.Name)))
		hasher.Write([]byte(artifact.URL))
		if artifact.SHA != nil {
			hasher.Write([]byte(*artifact.SHA))
		}
		if artifact.AuthType != nil {
			hasher.Write([]byte(*artifact.AuthType))
		}
		if artifact.AuthToken != nil {
			hasher.Write([]byte(*artifact.AuthToken))
		}
	}
	return hex.EncodeToString(hasher.Sum(nil))
}

// ipxeFabricateCachedURLs is IpxeScriptRenderer::fabricate_cached_urls. It
// returns a copy; artifacts that are RemoteOnly, LocalOnly or already cached
// are left alone, the rest get ${base_url}/<sha or sha256(name+url)>.
func ipxeFabricateCachedURLs(script *ipxeScript) *ipxeScript {
	out := *script
	out.Parameters = append([]ipxeTemplateParameter{}, script.Parameters...)
	out.Artifacts = append([]ipxeTemplateArtifact{}, script.Artifacts...)
	for i := range out.Artifacts {
		artifact := &out.Artifacts[i]
		if artifact.CacheStrategy == ipxeRemoteOnly || artifact.CacheStrategy == ipxeLocalOnly ||
			artifact.CachedURL != nil {
			continue
		}
		var hash string
		if artifact.SHA != nil {
			hash = *artifact.SHA
		} else {
			sum := sha256.Sum256([]byte(artifact.Name + artifact.URL))
			hash = hex.EncodeToString(sum[:])
		}
		cached := "${base_url}/" + hash
		artifact.CachedURL = &cached
	}
	return &out
}

// ipxeValidateReservedParams is validate_reserved_params.
func ipxeValidateReservedParams(reserved []ipxeTemplateParameter, template *ipxeTemplate) error {
	provided := map[string]bool{}
	for i := range reserved {
		provided[ipxeToLower(reserved[i].Name)] = true
	}
	required := map[string]bool{}
	for _, name := range template.ReservedParams {
		required[ipxeToLower(name)] = true
	}
	for _, name := range template.ReservedParams {
		if !provided[ipxeToLower(name)] {
			return ipxeNewError(ipxeErrMissingReservedParameter, name)
		}
	}
	for i := range reserved {
		if !required[ipxeToLower(reserved[i].Name)] {
			return ipxeNewError(ipxeErrUnexpectedReservedParameter, reserved[i].Name)
		}
	}
	return nil
}

// ipxeCheckUnreplacedPlaceholders is check_unreplaced_placeholders: every
// "{{" up to the next "}}" is reported.
func ipxeCheckUnreplacedPlaceholders(result string) error {
	unreplaced := []string{}
	start := 0
	for {
		pos := strings.Index(result[start:], "{{")
		if pos < 0 {
			break
		}
		abs := start + pos
		end := strings.Index(result[abs:], "}}")
		if end < 0 {
			break
		}
		unreplaced = append(unreplaced, result[abs:abs+end+2])
		start = abs + end + 2
	}
	if len(unreplaced) > 0 {
		return ipxeNewError(ipxeErrUnreplacedPlaceholders, strings.Join(unreplaced, ", "))
	}
	return nil
}

// ipxeLines is Rust's str::lines: split on "\n", drop one trailing "\r" from
// each line, and yield no final empty line after a trailing "\n".
func ipxeLines(s string) []string {
	lines := []string{}
	for s != "" {
		line := s
		if i := strings.IndexByte(s, '\n'); i >= 0 {
			line, s = s[:i], s[i+1:]
		} else {
			s = ""
		}
		lines = append(lines, strings.TrimSuffix(line, "\r"))
	}
	return lines
}

// ipxeTrimEnd is Rust's str::trim_end: it removes trailing White_Space.
func ipxeTrimEnd(s string) string {
	return strings.TrimRightFunc(s, func(r rune) bool { return unicode.Is(unicode.White_Space, r) })
}

// ipxeToLower is Rust's str::to_lowercase. It differs from strings.ToLower in
// two places: U+0130 lowercases to "i" + U+0307, and capital sigma lowercases
// to final sigma at the end of a word.
func ipxeToLower(s string) string {
	ascii := true
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= utf8.RuneSelf {
			ascii = false
			break
		}
	}
	if ascii {
		return strings.ToLower(s)
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		switch {
		case r == utf8.RuneError && size == 1:
			// Not valid UTF-8; a Rust String cannot hold this. Keep the byte.
			b.WriteByte(s[i])
		case r == 'Σ':
			if ipxeCaseIgnorableThenCased(s[:i], true) && !ipxeCaseIgnorableThenCased(s[i+size:], false) {
				b.WriteRune('ς')
			} else {
				b.WriteRune('σ')
			}
		case r == 'İ':
			b.WriteString("i̇")
		default:
			b.WriteRune(unicode.ToLower(r))
		}
		i += size
	}
	return b.String()
}

// ipxeCaseIgnorableThenCased is the helper of the same name in Rust's
// to_lowercase: skip Case_Ignorable characters (backwards when reverse is
// set), then report whether the next character is Cased.
func ipxeCaseIgnorableThenCased(s string, reverse bool) bool {
	for s != "" {
		var r rune
		var size int
		if reverse {
			r, size = utf8.DecodeLastRuneInString(s)
			s = s[:len(s)-size]
		} else {
			r, size = utf8.DecodeRuneInString(s)
			s = s[size:]
		}
		if ipxeCaseIgnorable(r) {
			continue
		}
		return ipxeCased(r)
	}
	return false
}

// ipxeCased is the Unicode Cased property.
func ipxeCased(r rune) bool {
	return unicode.In(r, unicode.Ll, unicode.Lu, unicode.Lt, unicode.Other_Lowercase, unicode.Other_Uppercase)
}

// ipxeCaseIgnorable is the Unicode Case_Ignorable property: Mn, Me, Cf, Lm,
// Sk, or Word_Break of MidLetter, MidNumLet or Single_Quote.
func ipxeCaseIgnorable(r rune) bool {
	switch r {
	case 0x0027, 0x002E, 0x003A, 0x00B7, 0x0387, 0x055F, 0x05F4, 0x2018, 0x2019, 0x2024, 0x2027,
		0xFE13, 0xFE52, 0xFE55, 0xFF07, 0xFF0E, 0xFF1A:
		return true
	}
	return unicode.In(r, unicode.Mn, unicode.Me, unicode.Cf, unicode.Lm, unicode.Sk)
}

// ipxeParseTemplatesYAML parses the YAML subset templates.yaml uses, and
// nothing else. Anything outside that subset is an error naming the line; no
// input is skipped except blank lines and whole-line comments.
//
// The subset:
//
//	templates:
//	  - id: <scalar>
//	    name: <scalar>
//	    description: <scalar>
//	    visibility: internal|public      (optional, alias: scope)
//	    required_params:                 (optional; also reserved_params,
//	      - <scalar>                      required_artifacts)
//	    template: |                      (literal block scalar, clip chomping)
//	      ...
//	    template: ""                     (or a scalar)
//
// A scalar is a single-line plain scalar, or a double-quoted string with no
// escapes.
func ipxeParseTemplatesYAML(data string) ([]ipxeTemplate, error) {
	const (
		itemPrefix = "  - "
		keyIndent  = "    "
		listPrefix = "      - "
	)
	lines := strings.Split(data, "\n")
	fail := func(lineIdx int, format string, args ...any) ([]ipxeTemplate, error) {
		return nil, fmt.Errorf("ipxe templates: line %d: %s", lineIdx+1, fmt.Sprintf(format, args...))
	}
	for i, line := range lines {
		if strings.ContainsAny(line, "\t\r") {
			return fail(i, "tab or carriage return")
		}
		if strings.HasSuffix(line, " ") {
			return fail(i, "trailing space")
		}
	}
	skippable := func(line string) bool {
		trimmed := strings.TrimLeft(line, " ")
		return trimmed == "" || strings.HasPrefix(trimmed, "#")
	}

	i := 0
	for i < len(lines) && skippable(lines[i]) {
		i++
	}
	if i == len(lines) || lines[i] != "templates:" {
		return fail(min(i, len(lines)-1), "expected `templates:`")
	}
	i++

	var templates []ipxeTemplate
	var current *ipxeTemplate
	var seen map[string]bool
	finish := func(lineIdx int) error {
		if current == nil {
			return nil
		}
		for _, key := range []string{"id", "name", "description", "template"} {
			if !seen[key] {
				return fmt.Errorf("ipxe templates: line %d: template %q is missing `%s`", lineIdx+1, current.ID, key)
			}
		}
		templates = append(templates, *current)
		current = nil
		return nil
	}

	for i < len(lines) {
		line := lines[i]
		if skippable(line) {
			i++
			continue
		}
		var entry string
		switch {
		case strings.HasPrefix(line, itemPrefix):
			if err := finish(i); err != nil {
				return nil, err
			}
			current = &ipxeTemplate{}
			seen = map[string]bool{}
			entry = line[len(itemPrefix):]
		case strings.HasPrefix(line, keyIndent) && current != nil:
			entry = line[len(keyIndent):]
		default:
			return fail(i, "unexpected line %q", line)
		}

		colon := strings.IndexByte(entry, ':')
		if colon <= 0 {
			return fail(i, "expected `key: value`, got %q", entry)
		}
		key, rest := entry[:colon], entry[colon+1:]
		for _, c := range key {
			if (c < 'a' || c > 'z') && c != '_' {
				return fail(i, "unexpected key %q", key)
			}
		}
		value := ""
		if rest != "" {
			if !strings.HasPrefix(rest, " ") || strings.HasPrefix(rest, "  ") {
				return fail(i, "expected one space after `%s:`", key)
			}
			value = rest[1:]
		}
		if key == "scope" {
			key = "visibility" // #[serde(alias = "scope")]
		}
		if seen[key] {
			return fail(i, "duplicate key `%s`", key)
		}
		seen[key] = true
		keyLine := i
		i++

		switch key {
		case "id", "name", "description", "visibility":
			text, err := ipxeParseYAMLScalar(value)
			if err != nil {
				return fail(keyLine, "`%s`: %v", key, err)
			}
			switch key {
			case "id":
				current.ID = text
			case "name":
				current.Name = text
			case "description":
				current.Description = text
			case "visibility":
				switch text {
				case "internal":
					current.Public = false
				case "public":
					current.Public = true
				default:
					return fail(keyLine, "unknown visibility %q", text)
				}
			}

		case "template":
			if value != "|" {
				text, err := ipxeParseYAMLScalar(value)
				if err != nil {
					return fail(keyLine, "`template`: %v", err)
				}
				current.Template = text
				break
			}
			// Literal block scalar. Its indentation is that of its first
			// line, which must be deeper than the key's.
			if i == len(lines) || lines[i] == "" {
				return fail(keyLine, "block scalar must start on the next line")
			}
			indent := len(lines[i]) - len(strings.TrimLeft(lines[i], " "))
			if indent <= len(keyIndent) {
				return fail(i, "block scalar is not indented deeper than its key")
			}
			var content []string
			for i < len(lines) {
				blockLine := lines[i]
				if blockLine == "" {
					content = append(content, "")
					i++
					continue
				}
				lineIndent := len(blockLine) - len(strings.TrimLeft(blockLine, " "))
				if lineIndent >= indent {
					content = append(content, blockLine[indent:])
					i++
					continue
				}
				if lineIndent > len(keyIndent) {
					return fail(i, "block scalar line is indented less than its first line")
				}
				break
			}
			// Clip chomping: exactly one trailing newline.
			for len(content) > 0 && content[len(content)-1] == "" {
				content = content[:len(content)-1]
			}
			current.Template = strings.Join(content, "\n") + "\n"

		case "required_params", "reserved_params", "required_artifacts":
			if value != "" {
				return fail(keyLine, "`%s` must be a block sequence", key)
			}
			var items []string
			for i < len(lines) {
				if skippable(lines[i]) {
					i++
					continue
				}
				if !strings.HasPrefix(lines[i], listPrefix) {
					break
				}
				text, err := ipxeParseYAMLScalar(lines[i][len(listPrefix):])
				if err != nil {
					return fail(i, "`%s` item: %v", key, err)
				}
				items = append(items, text)
				i++
			}
			if len(items) == 0 {
				return fail(keyLine, "`%s` has no items", key)
			}
			switch key {
			case "required_params":
				current.RequiredParams = items
			case "reserved_params":
				current.ReservedParams = items
			case "required_artifacts":
				current.RequiredArtifacts = items
			}

		default:
			return fail(keyLine, "unknown key `%s`", key)
		}
	}
	if err := finish(len(lines) - 1); err != nil {
		return nil, err
	}
	if len(templates) == 0 {
		return nil, fmt.Errorf("ipxe templates: no templates")
	}
	return templates, nil
}

// ipxeParseYAMLScalar accepts a single-line plain scalar that YAML reads as
// the same string, or a double-quoted string without escapes.
func ipxeParseYAMLScalar(value string) (string, error) {
	if value == "" {
		return "", fmt.Errorf("empty value")
	}
	if value[0] == '"' {
		if len(value) < 2 || value[len(value)-1] != '"' {
			return "", fmt.Errorf("unterminated double-quoted string %q", value)
		}
		inner := value[1 : len(value)-1]
		if strings.ContainsAny(inner, "\"\\") {
			return "", fmt.Errorf("unsupported double-quoted string %q", value)
		}
		return inner, nil
	}
	if strings.ContainsRune("-?:,[]{}#&*!|>'%@`", rune(value[0])) || value[0] == ' ' {
		return "", fmt.Errorf("unsupported plain scalar %q", value)
	}
	if strings.Contains(value, ": ") || strings.Contains(value, " #") || strings.HasSuffix(value, ":") {
		return "", fmt.Errorf("unsupported plain scalar %q", value)
	}
	switch value {
	case "~", "null", "Null", "NULL":
		return "", fmt.Errorf("null is not a string")
	}
	return value, nil
}

// ipxeStaticMenuTemplate is STATIC_IPXE_MENU_TEMPLATE: a byte-identical copy of
// pxe/ipxe/local/embed.ipxe (Go cannot embed a file outside the module). The
// backticks in the script are spliced in as interpreted strings.
// TestIpxeStaticMenuMatchesSource pins the copy against the source file.
const ipxeStaticMenuTemplate = `#!ipxe

set esc:hex 1b
set bold ${esc:string}[1m
set boldoff ${esc:string}[22m

set white ${esc:string}[37m

#color --rgb 0x76b900 7
#cpair --foreground 7 --background 9 0

:start
echo ${bold}${white}NICo${boldoff} - ${version}
prompt --key p --timeout 4000 Hit the ${bold}p${boldoff} key to open NICo menu... && goto nico_menu || goto nico

:whoami
set nico-after-network whoami_ready
goto configure_network

:whoami_ready
time chain --autofree ${nico-pxe-base}/api/v0/pxe/whoami
goto nico_menu

:nico
set nico-after-network nico_ready
goto configure_network

:nico_ready
set nico-boot-attempt:int32 0
set nico-boot-max-attempts 100

:fetch_nico_boot
inc nico-boot-attempt
imgfree nico-boot ||
set nico-retry-provisioning 0
echo NICo boot attempt ${nico-boot-attempt}/${nico-boot-max-attempts}
time imgfetch --name nico-boot ${nico-pxe-base}/api/v0/pxe/boot?buildarch=${buildarch}&platform=${platform}&manufacturer=${manufacturer}&product=${product}&serial=${serial} || goto retry_nico_download
time imgexec nico-boot && goto exit_to_firmware || goto retry_nico_boot

:retry_nico_download
set nico-boot-error ${errno:hexraw}

:retry_nico_attempt
echo NICo boot attempt ${nico-boot-attempt}/${nico-boot-max-attempts} failed: ${nico-boot-error} (https://ipxe.org/${nico-boot-error})
iseq ${nico-boot-attempt} ${nico-boot-max-attempts} && goto error_handler ||
prompt --key p --timeout 10000 Hit the ${bold}p${boldoff} key to open NICo menu; retrying in 10 seconds... && goto nico_menu ||
goto fetch_nico_boot

# Core sets this flag to 1 when the response consumes a one-time custom PXE request.
:retry_nico_boot
set nico-boot-error ${errno:hexraw}
iseq ${nico-retry-provisioning} 1 || goto retry_nico_attempt
imgstat nico-boot || goto error_handler
prompt --key p --timeout 30000 Hit the ${bold}p${boldoff} key to open NICo menu; retrying in 30 seconds... && goto nico_menu ||
time imgexec nico-boot && goto exit_to_firmware || goto retry_nico_boot

:configure_network
clear nico-discovered-pxe-url
clear http-source6
# Reset the interface open order used by netX before DHCP.
ifclose ||
# Try DHCPv4 first to preserve the boot path on dual-stack networks.
ifconf -c dhcp || goto configure_ipv6
# Use the DHCP next-server on port 80 unless the active interface advertises a URL.
set nico-pxe-base http://${next-server}
isset -- ${netX.dhcp/43.72:string} || goto ${nico-after-network}
set nico-discovered-pxe-url ${netX.dhcp/43.72:string}
set nico-pxe-base ${nico-discovered-pxe-url}
goto ${nico-after-network}

:configure_ipv6
# Without a configured network, return to firmware instead of retrying a fetch.
ifconf -c ipv6 || goto exit_to_firmware
# Core must have registered the exact HTTP source address.
# Prefer the lease: stateful allocation replaces Core's inferred SLAAC address.
isset ${netX.dhcpv6/ip6} || goto configure_slaac
set http-source6 ${netX.dhcpv6/ip6}%${netX/ifname}
goto ipv6_ready

:configure_slaac
# Core can infer iPXE's EUI-64 address from a relayed Information-Request
# on opted-in segments.
# Use NDP settings explicitly; generic ` + "`" + `ip6` + "`" + ` can select a link-local address.
isset ${netX.ndp/ip6} || goto missing_ipv6_address
set http-source6 ${netX.ndp/ip6}%${netX/ifname}

:ipv6_ready
isset ${cwuri} || goto missing_boot_uri
# The server named by ` + "`" + `cwuri` + "`" + ` must also serve ` + "`" + `/api/v0/pxe/` + "`" + `. An empty base
# reuses that URI's scheme, server, and port.
clear nico-pxe-base
goto ${nico-after-network}

:missing_ipv6_address
echo NICo IPv6 boot requires a DHCPv6 lease or SLAAC address.
goto exit_to_firmware

:missing_boot_uri
echo NICo IPv6 boot requires an inherited HTTP boot URI.
goto exit_to_firmware

:exit_to_firmware
# Close the interface first: firmware's next loader hangs on some NICs otherwise.
ifclose ||
exit 1

:nico_menu
menu NICo - ${hostname}
item nico Boot according to NICo workflow
item whoami Print information about this machine
item localboot Boot to local drive
#item netconfig Manual network configuration
#item vlan Manual VLAN configuration
item retry Retry boot
item debug iPXE Debug Shell
item reboot Reboot System
choose --default nico --timeout 5000 target && goto ${target}
prompt --key p --timeout 4000 Hit the ${bold}p${boldoff} key to open NICo menu...
goto nico_menu

:localboot
# Close the interface first: firmware's next loader hangs on some NICs otherwise.
ifclose ||
exit

:retry
goto start

:error_handler
prompt --key p --timeout 4000 Hit the ${bold}p${boldoff} key to continue (4 seconds timeout)...
goto nico_menu

:debug
echo Type "exit" to return to menu
shell
goto nico_menu

:reboot
reboot
goto start
`
