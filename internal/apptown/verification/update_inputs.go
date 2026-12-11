package verification

import (
	"bytes"
	"context"
	"fmt"
	"io/fs"
	"math/big"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"

	"strings"
	"time"

	"github.com/google/go-containerregistry/pkg/name"

	"github.com/BurntSushi/toml"
	"github.com/flokkit/apptown/internal/apptown/imagelines"
	"github.com/flokkit/apptown/internal/clock"
	"github.com/flokkit/apptown/internal/deploy/appcontract"
	"github.com/flokkit/apptown/internal/fault"
	"github.com/flokkit/apptown/internal/imageline"
	"github.com/flokkit/apptown/internal/packagefacts"
	"gopkg.in/yaml.v3"
)

// UpdateInputs records the tool declarations and image inputs from a committed
// tree. The routine check and standing assessment compare these independently
// of the model’s scope judgement.
func UpdateInputs(tree string) (map[string]any, error) {
	out := map[string]any{}
	err := filepath.WalkDir(tree, func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			return nil
		}
		base := filepath.Base(name)
		config := base == "mise.toml" || base == ".mise.toml" || (strings.HasPrefix(base, "mise.") || strings.HasPrefix(base, ".mise.")) && strings.HasSuffix(base, ".toml") || strings.Contains(filepath.ToSlash(name), "/.mise/") && strings.HasSuffix(base, ".toml")
		legacy := base == ".tool-versions" || base == ".python-version" || base == ".node-version" || base == ".ruby-version" || base == ".go-version"
		docker := base == "Dockerfile"
		contract := filepath.ToSlash(name) == filepath.ToSlash(filepath.Join(tree, ".apptown/app.yaml"))
		if !config && !legacy && !docker && !contract {
			return nil
		}
		rel, err := filepath.Rel(tree, name)
		if err != nil {
			return err
		}
		if !entry.Type().IsRegular() {
			return fmt.Errorf("update input %s must be a regular file", rel)
		}
		raw, err := os.ReadFile(name)
		if err != nil {
			return err
		}
		switch {
		case config:
			var doc map[string]any
			if err := toml.Unmarshal(raw, &doc); err != nil {
				return err
			}
			if tools, ok := doc["tools"]; ok {
				out[rel] = tools
			}
			// Includes can change which tool declarations the build reads.
			if env, ok := doc["env"]; ok {
				out[rel+":env"] = env
			}
		case docker:
			out[rel] = dockerBaseInputs(raw)
		case contract:
			var doc any
			if err := yaml.Unmarshal(raw, &doc); err != nil {
				return err
			}
			images := map[string]any{}
			var walk func(any, string)
			walk = func(value any, path string) {
				switch value := value.(type) {
				case map[string]any:
					for k, v := range value {
						if k == "staticServer" {
							out["staticServer"] = v
						} else if k == "image" || k == "build" {
							images[path+"/"+k] = v
						}
						walk(v, path+"/"+k)
					}
				case []any:
					for i, v := range value {
						walk(v, fmt.Sprintf("%s/%d", path, i))
					}
				}
			}
			walk(doc, "")
			out[rel] = images
		default:
			out[rel] = string(raw)
		}
		return nil
	})
	return out, err
}

// Only single-line, backslash-free FROM operands have a bounded relaxation.
// Other instructions may continue across lines; ambiguous escapes, multiline
// FROM/ARG, escape directives and heredocs keep the complete file exact.
// ARGs and other parser directives remain exact inputs.
type dockerInputs struct {
	Exact  string
	Lines  []string
	Stages []dockerStage
}
type dockerStage struct {
	Flags, Alias, Operand string
	External              bool
	Repository, Variant   string
}

var tagVersion = regexp.MustCompile(`^[0-9]+(?:\.[0-9]+)*`)
var inputWords = regexp.MustCompile(`\S+`)
var declaredVersion = regexp.MustCompile(`^[0-9]+(?:\.[0-9]+)*$`)
var patchVersion = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+$`)

// vendorVersion is mise's vendor spelling (temurin-21.0.5+11.0.LTS,
// corretto-21.0.5.11.1, oracle-graalvm-21.0.5). After the major, the digits
// are the vendor's own build numbering, which image tags spell differently
// (eclipse-temurin:21.0.5_11), so only the major declares a line.
var vendorVersion = regexp.MustCompile(`^[a-z][a-z0-9]*(?:-[a-z][a-z0-9]*)*-([0-9]+)(?:[.+_][0-9A-Za-z.+_-]*)?$`)

func dockerBaseInputs(raw []byte) dockerInputs {
	exact := dockerInputs{Exact: string(raw)}
	if bytes.ContainsAny(raw, "\x00\r") || bytes.Contains(raw, []byte("<<")) {
		return exact
	}
	for _, c := range raw {
		if c == 127 || c < 32 && c != '\n' && c != '\t' {
			return exact
		}
	}
	out := dockerInputs{}
	aliases := map[string]bool{}
	lines := strings.Split(string(raw), "\n")
	for i := 0; i < len(lines); i++ {
		line := lines[i]
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "#") {
			key, _, directive := strings.Cut(strings.TrimSpace(strings.TrimPrefix(trimmed, "#")), "=")
			if directive && strings.EqualFold(strings.TrimSpace(key), "escape") {
				return exact
			}
			if directive {
				out.Lines = append(out.Lines, line)
			}
			continue
		}
		multiline := false
		for {
			end := strings.TrimRight(line, " \t")
			if strings.HasSuffix(end, `\\`) {
				// An escaped terminal backslash must never hide the next FROM/ARG.
				return exact
			}
			if !strings.HasSuffix(end, `\`) {
				break
			}
			multiline = true
			line = strings.TrimSuffix(end, `\`)
			for i++; i < len(lines); i++ {
				next := strings.TrimSpace(lines[i])
				if next != "" && !strings.HasPrefix(next, "#") {
					line += lines[i]
					break
				}
			}
		}
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		if (strings.EqualFold(fields[0], "FROM") || strings.EqualFold(fields[0], "ARG")) && (multiline || strings.Contains(line, `\`)) {
			return exact
		}
		if strings.EqualFold(fields[0], "ARG") {
			out.Lines = append(out.Lines, line)
		}
		if !strings.EqualFold(fields[0], "FROM") {
			continue
		}
		out.Lines = append(out.Lines, "FROM")
		f := fields[1:]
		stage := dockerStage{}
		for len(f) > 0 && strings.HasPrefix(f[0], "--") {
			stage.Flags += f[0] + " "
			f = f[1:]
		}
		if len(f) != 1 && !(len(f) == 3 && strings.EqualFold(f[1], "AS")) {
			return exact
		}
		stage.Operand = f[0]
		if len(f) == 3 {
			stage.Alias = f[2]
		}
		stage.External = !aliases[strings.ToLower(stage.Operand)] && !strings.EqualFold(stage.Operand, "scratch") && !strings.Contains(stage.Operand, "$")
		if stage.External {
			operand, digest, hasDigest := strings.Cut(stage.Operand, "@")
			if hasDigest {
				if _, err := name.NewDigest(operand + "@" + digest); err != nil {
					return exact
				}
			}
			ref, err := name.NewTag(operand)
			if err != nil {
				return exact
			}
			stage.Repository = ref.Context().Name()
			// An absent tag has the same variant as Docker's implicit latest.
			tag := ref.TagStr()
			stage.Variant = tagVersion.ReplaceAllString(tag, "")
		}
		out.Stages = append(out.Stages, stage)
		if stage.Alias != "" {
			aliases[strings.ToLower(stage.Alias)] = true
		}
	}
	return out
}

// ImageUpdates bounds image moves and witnesses candidate digests at the registry.
type ImageUpdates struct {
	Resolver     imagelines.Resolver
	declarations []string
	Scope        imageline.Scope
	Security     bool
	// ToolchainPatches is the owner's Toolchain patches choice: mise and
	// version files may move a patch within their minor, and an image on a
	// declared toolchain line may move within that declaration's minor.
	ToolchainPatches bool
	Readings         *[]imagelines.Reading
	// facts reads endoflife.date's cycles, which are an image's release
	// lines; nil leaves every line unknown (x.y). now is the rules' clock.
	facts MajorFacts
	now   func() time.Time
	// Lines records each moved image's release line decision, with any
	// unknown line, as evidence.
	Lines *[]MajorMove
	read  *supports
}

// UpdateScope is the image scope authorized by the dependency level.
func UpdateScope(level string) imageline.Scope {
	if level == "aggressive" {
		return imageline.Major
	}
	return imageline.Minor
}
func (p ImageUpdates) compare(ctx context.Context, old, next string) error {
	if old == next {
		return nil
	}
	if _, err := name.NewDigest(next); err != nil {
		return fmt.Errorf("image update must name a digest: %s", next)
	}
	if p.Security {
		return nil
	}
	if p.Resolver == nil {
		return fault.New(fault.Unavailable, "image registry readings are unavailable")
	}
	line, scope, err := imageline.UpdateLine(old, p.Scope, p.declarations)
	if err != nil {
		return err
	}
	// A declared toolchain sets its image's line whatever the dependency
	// level: aggressive never moves a declared toolchain's major, because
	// that is a toolchain change. Toolchain patches widen the declared line
	// to its minor (1.27.0 → 1.27), the same move mise may make.
	declared := scope == imageline.Line
	if declared && p.ToolchainPatches {
		scope = imageline.Patch
	}
	if err := imageline.Allows(old, next, line, scope); err != nil {
		if declared {
			return fmt.Errorf("%w; the project's toolchain declaration sets this line, and a move beyond it changes the toolchain: move the declaration and the image together in a change a person accepts", err)
		}
		return err
	}
	release, err := p.releaseLine(ctx, old, next)
	if err != nil {
		return err
	}
	// The registry reading is of the newest build on the line the move may
	// take: the release line, unless a declaration or Including major
	// already decided it.
	if release != "" && !declared && p.Scope != imageline.Major {
		line, scope = release, imageline.Line
	}
	checkPhase(ctx, "image registry tags for "+line)
	answer, err := p.Resolver.Answer(ctx, line, scope)
	if err != nil {
		return fault.Wrap(fault.Unavailable, fmt.Errorf("image update is unknown: %w", err))
	}
	if p.Readings != nil {
		*p.Readings = append(*p.Readings, answer)
	}
	_, nextDigest, _ := strings.Cut(next, "@")
	checkPhase(ctx, "image registry digest for "+next)
	digest, err := p.Resolver.Digest(ctx, next)
	if err != nil {
		return fault.Wrap(fault.Unavailable, fmt.Errorf("image update is unknown: %w", err))
	}
	if nextDigest != digest {
		return fmt.Errorf("image %s does not match the registry digest %s", next, digest)
	}

	return nil
}

// releaseLine holds an image move to the old tag's release line
// (endoflife.date's cycle for the image's product, x.y when unknown): at
// Routine it may not leave it; at Including major it leaves it only when the
// rules say the newest line is due. It returns the release line as an image
// reference (php:8.3-apache) when the tag has a version.
func (p ImageUpdates) releaseLine(ctx context.Context, old, next string) (string, error) {
	a, err := imageline.Parse(old, imageline.Line)
	if err != nil {
		return "", err
	}
	b, err := imageline.Parse(next, imageline.Line)
	if err != nil {
		return "", err
	}
	if a.Prefix == "" || b.Prefix == "" {
		return "", nil
	}
	repo := a.Repository.Name()
	if a.Repository.RegistryStr() == name.DefaultRegistry {
		repo = a.Repository.RepositoryStr()
	}
	pkg := packagefacts.Package{Type: packagefacts.Docker, Name: repo}
	read := p.read
	if read == nil {
		read = &supports{facts: p.facts}
	}
	support, supportErr := read.of(ctx, pkg)
	fromLine, unknown := releaseLine(pkg, support, supportErr, a.Prefix)
	toLine, _ := releaseLine(pkg, support, supportErr, b.Prefix)
	mv := MajorMove{Package: pkg, From: a.Prefix, To: b.Prefix, FromLine: fromLine, ToLine: toLine, Allowed: true, LineUnknown: unknown}
	record := func() {
		if p.Lines != nil {
			*p.Lines = append(*p.Lines, mv)
		}
	}
	ref := a.Repository.Tag(fromLine + a.Variant).Name()
	if onLine(b.Prefix, fromLine) {
		mv.ToLine = fromLine
		mv.Why = fmt.Sprintf("%s stays on its line %s%s.", b.Prefix, fromLine, lineSource(support, supportErr))
		record()
		return ref, nil
	}
	if p.Scope != imageline.Major {
		mv.Allowed, mv.Routine = false, true
		mv.Why = fmt.Sprintf("%s leaves its line %s%s; Routine keeps it on %s.", b.Prefix, fromLine, lineSource(support, supportErr), fromLine)
		record()
		return "", fmt.Errorf("image %s: %s", next, mv.Text())
	}
	d := decideLine(ctx, clock.Or(p.now)(), p.facts, read, mv, nil)
	d.To = mv.To
	mv = d
	record()
	if !mv.Allowed {
		return "", fmt.Errorf("image %s: %s", next, mv.Text())
	}
	return "", nil
}

// CompareUpdateInputs is the shared deterministic boundary for agent updates.
// The Toolchain patches choice permits exact same-minor toolchain patch moves.
func CompareUpdateInputs(ctx context.Context, before, after map[string]any, baseImages bool, images ImageUpdates) error {
	images.declarations = declaredTools(before)
	images.read = &supports{facts: images.facts}
	keys := make([]string, 0, len(before)+len(after))
	for k := range before {
		keys = append(keys, k)
	}
	for k := range after {
		if _, ok := before[k]; !ok {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	for _, k := range keys {
		a, aok := before[k]
		b, bok := after[k]
		if aok && bok && reflect.DeepEqual(a, b) {
			continue
		}
		refuse := func(why string) error {
			return fmt.Errorf("Changes the Dockerfile beyond image versions; your settings allow only image version changes. %s: %s", k, why)
		}
		if k == "staticServer" {
			old, _ := a.(string)
			next, _ := b.(string)
			if !baseImages {
				return fmt.Errorf("Moves a base image; base image updates are turned off. staticServer")
			}
			if old == "" {
				return fmt.Errorf("Adds staticServer; an update moves an existing pin and never adds one")
			}
			if err := appcontract.ValidateStaticServer(next); err != nil {
				return err
			}
			if err := images.compare(ctx, old, next); err != nil {
				return err
			}
			continue
		}
		if aok && bok {
			if x, ok := a.(dockerInputs); ok {
				y, ok := b.(dockerInputs)
				if !ok || x.Exact != "" || y.Exact != "" || !reflect.DeepEqual(x.Lines, y.Lines) || len(x.Stages) != len(y.Stages) {
					return refuse("Dockerfile structure or ARG inputs changed")
				}
				for i, old := range x.Stages {
					next := y.Stages[i]
					why := ""
					switch {
					case old.Flags != next.Flags || old.Alias != next.Alias:
						why = "flags or stage alias changed"
					case !old.External || !next.External:
						if old.Operand != next.Operand {
							why = "stage, scratch or variable operand changed"
						}
					case !baseImages && old.Operand != next.Operand:
						return fmt.Errorf("Moves a base image; base image updates are turned off. %s: stage %d", k, i+1)
					case old.Repository != next.Repository:
						why = fmt.Sprintf("%s → %s changes the image", old.Operand, next.Operand)
					case old.Variant != next.Variant:
						why = fmt.Sprintf("variant %s → %s", old.Variant, next.Variant)
					}
					if why == "" && old.External && next.External && old.Operand != next.Operand {
						if err := images.compare(ctx, old.Operand, next.Operand); err != nil {
							return fmt.Errorf("Changes the Dockerfile beyond image versions; your settings allow only image version changes. %s: stage %d: %w", k, i+1, err)
						}
					}
					if why != "" {
						return refuse(fmt.Sprintf("stage %d: %s", i+1, why))
					}
				}
				continue
			}
			if images.ToolchainPatches && !strings.Contains(k, ":") && k != ".apptown/app.yaml" && toolchainPatch(a, b) {
				continue
			}
		}
		if images.ToolchainPatches {
			return fmt.Errorf("Changes the toolchain version or build inputs beyond a patch: with Toolchain patches on, an exact x.y.z declaration may move only within its minor (a vendor JDK within its major); a declaration without a patch number already follows its newest patch and stays as it is. %s", k)
		}
		return fmt.Errorf("Changes the toolchain version or build inputs; your settings do not allow this change. %s", k)
	}
	return nil
}

func toolchainPatch(a, b any) bool {
	switch a := a.(type) {
	case map[string]any:
		next, ok := b.(map[string]any)
		if !ok || len(a) != len(next) {
			return false
		}
		for k, v := range a {
			w, ok := next[k]
			if !ok || !reflect.DeepEqual(v, w) && !toolchainPatch(v, w) {
				return false
			}
		}
		return true
	case string:
		next, ok := b.(string)
		if !ok {
			return false
		}
		oldFields, nextFields := strings.Fields(a), strings.Fields(next)
		if len(oldFields) != len(nextFields) || inputWords.ReplaceAllString(a, "") != inputWords.ReplaceAllString(next, "") {
			return false
		}
		for i, v := range oldFields {
			w := nextFields[i]
			if v == w {
				continue
			}
			if vendorPatch(v, w) {
				continue
			}
			if !patchVersion.MatchString(v) || !patchVersion.MatchString(w) || v[:strings.LastIndex(v, ".")] != w[:strings.LastIndex(w, ".")] {
				return false
			}
		}
		return true
	}
	return false
}

// declaredTools consumes the tool inputs already extracted from the before tree;
// environment and application declarations are not toolchain versions.
func declaredTools(inputs map[string]any) []string {
	var out []string
	add := func(v string) {
		if declaredVersion.MatchString(v) {
			out = append(out, v)
		} else if m := vendorVersion.FindStringSubmatch(v); m != nil {
			out = append(out, m[1])
		}
	}
	for path, value := range inputs {
		base := filepath.Base(path)
		if tools, ok := value.(map[string]any); ok && strings.HasSuffix(base, ".toml") {
			for _, v := range tools {
				if v, ok := v.(string); ok {
					add(v)
				}
			}
		}
		if raw, ok := value.(string); ok {
			if base == ".tool-versions" {
				for _, line := range strings.Split(raw, "\n") {
					fields := strings.Fields(line)
					if len(fields) == 2 {
						add(fields[1])
					}
				}
			} else if strings.HasPrefix(base, ".") && strings.HasSuffix(base, "-version") {
				add(strings.TrimSpace(raw))
			}
		}
	}
	return out
}

// Vendor declarations name a major line; compare every numeric release and build
// field without overflowing on vendor build numbers.
func vendorPatch(old, next string) bool {
	a, b := vendorVersion.FindStringSubmatchIndex(old), vendorVersion.FindStringSubmatchIndex(next)
	if a == nil || b == nil || old[:a[2]] != next[:b[2]] || old[a[2]:a[3]] != next[b[2]:b[3]] {
		return false
	}
	digits := regexp.MustCompile("[0-9]+")
	x, y := digits.FindAllString(old[a[2]:], -1), digits.FindAllString(next[b[2]:], -1)
	for i := 0; i < max(len(x), len(y)); i++ {
		u, v := new(big.Int), new(big.Int)
		if i < len(x) {
			u.SetString(x[i], 10)
		}
		if i < len(y) {
			v.SetString(y[i], 10)
		}
		if cmp := v.Cmp(u); cmp != 0 {
			return cmp > 0
		}
	}
	return true
}
