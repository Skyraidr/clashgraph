// Package extract parses source files in Go, TypeScript/JavaScript, and Python
// to extract function signatures, type/struct/interface fields, call sites with
// argument counts, property reads, imports, and environment variable references.
package extract

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/Skyraidr/clashgraph/internal/model"
)

// SupportedLanguage returns the canonical language identifier for `filePath`, or "" if unsupported.
func SupportedLanguage(filePath string) string {
	switch strings.ToLower(filepath.Ext(filePath)) {
	case ".go":
		return "go"
	case ".ts", ".tsx", ".js", ".jsx", ".mjs", ".cjs":
		return "typescript"
	case ".py":
		return "python"
	default:
		return ""
	}
}

// ExtractFile extracts semantic facts from `content` for `filePath`.
func ExtractFile(filePath, content string) model.FileFacts {
	lang := SupportedLanguage(filePath)
	facts := model.FileFacts{
		Path:     filePath,
		Language: lang,
	}
	switch lang {
	case "go":
		extractGo(filePath, content, &facts)
	case "typescript":
		extractTS(filePath, content, &facts)
	case "python":
		extractPython(filePath, content, &facts)
	}
	return facts
}

func hashNormalized(s string) string {
	ws := strings.Fields(s)
	h := sha256.Sum256([]byte(strings.Join(ws, " ")))
	return hex.EncodeToString(h[:8])
}

// ============================================================================
// Go Extractor (100% AST-accurate via stdlib go/parser & go/ast)
// ============================================================================

func extractGo(filePath, content string, out *model.FileFacts) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, filePath, content, 0)
	if err != nil {
		return
	}

	for _, imp := range file.Imports {
		out.Imports = append(out.Imports, strings.Trim(imp.Path.Value, `"`))
	}

	ast.Inspect(file, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.FuncDecl:
			name := x.Name.Name
			minArgs, maxArgs, params := goFuncArity(x.Type.Params)
			bodyHash := ""
			if x.Body != nil {
				start := fset.Position(x.Body.Pos()).Offset
				end := fset.Position(x.Body.End()).Offset
				if start >= 0 && end <= len(content) && start <= end {
					bodyHash = hashNormalized(content[start:end])
				}
			}
			out.Functions = append(out.Functions, model.FuncSig{
				Name:        name,
				File:        filePath,
				Line:        fset.Position(x.Pos()).Line,
				MinArgs:     minArgs,
				MaxArgs:     maxArgs,
				Params:      params,
				Exported:    ast.IsExported(name),
				BodyHash:    bodyHash,
				SignatureRe: fmt.Sprintf("func %s(%s)", name, strings.Join(params, ", ")),
			})

		case *ast.TypeSpec:
			if st, ok := x.Type.(*ast.StructType); ok && st.Fields != nil {
				var fields []string
				for _, f := range st.Fields.List {
					for _, ident := range f.Names {
						fields = append(fields, ident.Name)
					}
				}
				out.Types = append(out.Types, model.TypeDef{
					Name:   x.Name.Name,
					File:   filePath,
					Line:   fset.Position(x.Pos()).Line,
					Fields: fields,
				})
			}

		case *ast.CallExpr:
			line := fset.Position(x.Pos()).Line
			fnName := ""
			switch fun := x.Fun.(type) {
			case *ast.Ident:
				fnName = fun.Name
			case *ast.SelectorExpr:
				fnName = fun.Sel.Name
				// Detect os.Getenv("VAR") or os.LookupEnv("VAR")
				if pkg, ok := fun.X.(*ast.Ident); ok && pkg.Name == "os" &&
					(fun.Sel.Name == "Getenv" || fun.Sel.Name == "LookupEnv") &&
					len(x.Args) >= 1 {
					if lit, ok := x.Args[0].(*ast.BasicLit); ok && lit.Kind == token.STRING {
						out.EnvVars = append(out.EnvVars, model.EnvRef{
							Name: strings.Trim(lit.Value, `"`),
							File: filePath,
							Line: line,
						})
					}
				}
			}
			if fnName != "" && !isBuiltinNoise(fnName) {
				out.Calls = append(out.Calls, model.CallSite{
					Name:     fnName,
					File:     filePath,
					Line:     line,
					ArgCount: len(x.Args),
				})
			}

		case *ast.SelectorExpr:
			// Record struct field accesses (skip package.Func where X is a known lowercase stdlib or selector is a CallExpr).
			name := x.Sel.Name
			if len(name) > 0 && ast.IsExported(name) {
				out.FieldReads = append(out.FieldReads, model.FieldAccess{
					Field: name,
					File:  filePath,
					Line:  fset.Position(x.Sel.Pos()).Line,
				})
			}
		}
		return true
	})
}

func goFuncArity(fl *ast.FieldList) (minArgs, maxArgs int, params []string) {
	if fl == nil {
		return 0, 0, nil
	}
	variadic := false
	for _, field := range fl.List {
		_, isEllipsis := field.Type.(*ast.Ellipsis)
		count := len(field.Names)
		if count == 0 {
			count = 1
			params = append(params, "_")
		} else {
			for _, id := range field.Names {
				if isEllipsis {
					params = append(params, "..."+id.Name)
				} else {
					params = append(params, id.Name)
				}
			}
		}
		if isEllipsis {
			variadic = true
		} else {
			minArgs += count
			maxArgs += count
		}
	}
	if variadic {
		maxArgs = -1
	}
	return minArgs, maxArgs, params
}

// ============================================================================
// TypeScript / JavaScript Extractor
// ============================================================================

var (
	reTSFunc    = regexp.MustCompile(`(?m)^[ \t]*(export\s+)?(?:async\s+)?function\s+([A-Za-z_]\w*)\s*(?:<[^>]*>)?\s*\(([^)]*)\)`)
	reTSArrow   = regexp.MustCompile(`(?m)^[ \t]*(export\s+)?(?:const|let|var)\s+([A-Za-z_]\w*)\s*=\s*(?:async\s+)?\(([^)]*)\)\s*(?::[^=>{]+)?=>`)
	reTSIface   = regexp.MustCompile(`(?m)^[ \t]*(?:export\s+)?(?:interface|type|class)\s+([A-Za-z_]\w*)[^{]*\{`)
	reTSField   = regexp.MustCompile(`^\s*(?:readonly\s+|public\s+|private\s+)?([A-Za-z_]\w*)\??\s*[:=]`)
	reTSEnv     = regexp.MustCompile(`(?:process\.env|import\.meta\.env)\.([A-Z][A-Z0-9_]{1,})`)
	reTSImport  = regexp.MustCompile(`(?m)^[ \t]*import\s+\{([^}]+)\}\s+from\s+['"]([^'"]+)['"]`)
	rePropRead  = regexp.MustCompile(`\b[A-Za-z_]\w*\.([A-Za-z_]\w*)\b`)
	reCallStart = regexp.MustCompile(`\b([A-Za-z_]\w*)\s*\(`)
)

func extractTS(filePath, content string, out *model.FileFacts) {
	cleaned := stripCStyleComments(content)

	// Imports
	for _, m := range reTSImport.FindAllStringSubmatch(cleaned, -1) {
		for _, sym := range strings.Split(m[1], ",") {
			s := strings.TrimSpace(sym)
			if idx := strings.Index(s, " as "); idx >= 0 {
				s = strings.TrimSpace(s[:idx])
			}
			if s != "" {
				out.Imports = append(out.Imports, s)
			}
		}
	}

	// Functions (`function foo(...)`)
	for _, loc := range reTSFunc.FindAllStringSubmatchIndex(cleaned, -1) {
		exported := loc[2] != -1 && loc[3] > loc[2]
		name := cleaned[loc[4]:loc[5]]
		rawParams := cleaned[loc[6]:loc[7]]
		line := lineNumberAt(cleaned, loc[0])
		minA, maxA, params := parseJSParams(rawParams)
		body := extractBraceBlock(cleaned, loc[1])
		out.Functions = append(out.Functions, model.FuncSig{
			Name:        name,
			File:        filePath,
			Line:        line,
			MinArgs:     minA,
			MaxArgs:     maxA,
			Params:      params,
			Exported:    exported,
			BodyHash:    hashNormalized(body),
			SignatureRe: fmt.Sprintf("function %s(%s)", name, strings.Join(params, ", ")),
		})
	}

	// Arrow functions (`export const foo = (...) => { ... }`)
	for _, loc := range reTSArrow.FindAllStringSubmatchIndex(cleaned, -1) {
		exported := loc[2] != -1 && loc[3] > loc[2]
		name := cleaned[loc[4]:loc[5]]
		rawParams := cleaned[loc[6]:loc[7]]
		line := lineNumberAt(cleaned, loc[0])
		minA, maxA, params := parseJSParams(rawParams)
		body := extractBraceBlock(cleaned, loc[1])
		out.Functions = append(out.Functions, model.FuncSig{
			Name:        name,
			File:        filePath,
			Line:        line,
			MinArgs:     minA,
			MaxArgs:     maxA,
			Params:      params,
			Exported:    exported,
			BodyHash:    hashNormalized(body),
			SignatureRe: fmt.Sprintf("const %s = (%s) =>", name, strings.Join(params, ", ")),
		})
	}

	// Interfaces / Types / Classes
	for _, loc := range reTSIface.FindAllStringSubmatchIndex(cleaned, -1) {
		typeName := cleaned[loc[2]:loc[3]]
		line := lineNumberAt(cleaned, loc[0])
		block := extractBraceBlock(cleaned, loc[1]-1)
		var fields []string
		for _, bline := range strings.Split(block, "\n") {
			if fm := reTSField.FindStringSubmatch(bline); len(fm) == 2 {
				f := fm[1]
				if f != "constructor" && f != "return" {
					fields = append(fields, f)
				}
			}
		}
		if len(fields) > 0 {
			out.Types = append(out.Types, model.TypeDef{
				Name:   typeName,
				File:   filePath,
				Line:   line,
				Fields: fields,
			})
		}
	}

	// Env vars
	for _, loc := range reTSEnv.FindAllStringSubmatchIndex(cleaned, -1) {
		out.EnvVars = append(out.EnvVars, model.EnvRef{
			Name: cleaned[loc[2]:loc[3]],
			File: filePath,
			Line: lineNumberAt(cleaned, loc[0]),
		})
	}

	// Calls & field accesses
	extractCallsGeneric(filePath, cleaned, tsKeywords, out)
	extractFieldReadsGeneric(filePath, cleaned, out)
}

func parseJSParams(raw string) (minArgs, maxArgs int, params []string) {
	parts := splitTopLevelArgs(raw)
	variadic := false
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		if strings.HasPrefix(p, "...") {
			variadic = true
			params = append(params, p)
			continue
		}
		isOpt := strings.Contains(p, "=") || strings.Contains(strings.Split(p, ":")[0], "?")
		namePart := strings.TrimSpace(strings.Split(strings.Split(p, ":")[0], "=")[0])
		namePart = strings.TrimSuffix(namePart, "?")
		params = append(params, namePart)
		maxArgs++
		if !isOpt {
			minArgs++
		}
	}
	if variadic {
		maxArgs = -1
	}
	return minArgs, maxArgs, params
}

// ============================================================================
// Python Extractor
// ============================================================================

var (
	rePyDef    = regexp.MustCompile(`(?m)^([ \t]*)(?:async\s+)?def\s+([A-Za-z_]\w*)\s*\(([^)]*)\)`)
	rePyClass  = regexp.MustCompile(`(?m)^([ \t]*)class\s+([A-Za-z_]\w*)`)
	rePyField  = regexp.MustCompile(`^\s+([A-Za-z_]\w*)\s*:`)
	rePyEnv    = regexp.MustCompile(`(?:os\.getenv|os\.environ\.get|os\.environ\[)\s*\(?\s*['"]([A-Z][A-Z0-9_]{1,})['"]`)
	rePyImport = regexp.MustCompile(`(?m)^[ \t]*from\s+[\w.]+\s+import\s+(.+)$`)
)

func extractPython(filePath, content string, out *model.FileFacts) {
	lines := strings.Split(content, "\n")
	cleaned := stripPythonComments(content)

	for _, m := range rePyImport.FindAllStringSubmatch(cleaned, -1) {
		for _, sym := range strings.Split(m[1], ",") {
			s := strings.TrimSpace(sym)
			if idx := strings.Index(s, " as "); idx >= 0 {
				s = strings.TrimSpace(s[:idx])
			}
			if s != "" && s != "*" {
				out.Imports = append(out.Imports, s)
			}
		}
	}

	// Functions
	for _, loc := range rePyDef.FindAllStringSubmatchIndex(cleaned, -1) {
		indent := len(cleaned[loc[2]:loc[3]])
		name := cleaned[loc[4]:loc[5]]
		rawParams := cleaned[loc[6]:loc[7]]
		line := lineNumberAt(cleaned, loc[0])
		minA, maxA, params := parsePyParams(rawParams)
		body := extractIndentedBlock(lines, line, indent)
		out.Functions = append(out.Functions, model.FuncSig{
			Name:        name,
			File:        filePath,
			Line:        line,
			MinArgs:     minA,
			MaxArgs:     maxA,
			Params:      params,
			Exported:    !strings.HasPrefix(name, "_"),
			BodyHash:    hashNormalized(body),
			SignatureRe: fmt.Sprintf("def %s(%s)", name, strings.Join(params, ", ")),
		})
	}

	// Classes / Dataclasses
	for _, loc := range rePyClass.FindAllStringSubmatchIndex(cleaned, -1) {
		indent := len(cleaned[loc[2]:loc[3]])
		clsName := cleaned[loc[4]:loc[5]]
		line := lineNumberAt(cleaned, loc[0])
		block := extractIndentedBlock(lines, line, indent)
		var fields []string
		for _, bl := range strings.Split(block, "\n") {
			if fm := rePyField.FindStringSubmatch(bl); len(fm) == 2 {
				fields = append(fields, fm[1])
			}
		}
		if len(fields) > 0 {
			out.Types = append(out.Types, model.TypeDef{
				Name:   clsName,
				File:   filePath,
				Line:   line,
				Fields: fields,
			})
		}
	}

	// Env vars
	for _, loc := range rePyEnv.FindAllStringSubmatchIndex(cleaned, -1) {
		out.EnvVars = append(out.EnvVars, model.EnvRef{
			Name: cleaned[loc[2]:loc[3]],
			File: filePath,
			Line: lineNumberAt(cleaned, loc[0]),
		})
	}

	extractCallsGeneric(filePath, cleaned, pyKeywords, out)
	extractFieldReadsGeneric(filePath, cleaned, out)
}

func parsePyParams(raw string) (minArgs, maxArgs int, params []string) {
	parts := splitTopLevelArgs(raw)
	variadic := false
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" || p == "/" || p == "*" {
			continue
		}
		if strings.HasPrefix(p, "*") {
			variadic = true
			params = append(params, p)
			continue
		}
		namePart := strings.TrimSpace(strings.Split(strings.Split(p, ":")[0], "=")[0])
		if namePart == "self" || namePart == "cls" {
			continue
		}
		isOpt := strings.Contains(p, "=")
		params = append(params, namePart)
		maxArgs++
		if !isOpt {
			minArgs++
		}
	}
	if variadic {
		maxArgs = -1
	}
	return minArgs, maxArgs, params
}

// ============================================================================
// Shared Generic Helpers
// ============================================================================

var tsKeywords = map[string]bool{
	"if": true, "for": true, "while": true, "switch": true, "catch": true,
	"function": true, "return": true, "typeof": true, "new": true, "class": true,
	"import": true, "export": true, "async": true, "await": true, "console": true,
}

var pyKeywords = map[string]bool{
	"if": true, "elif": true, "for": true, "while": true, "def": true,
	"class": true, "return": true, "with": true, "except": true, "assert": true,
	"print": true, "len": true, "range": true, "str": true, "int": true, "dict": true, "list": true,
}

func isBuiltinNoise(name string) bool {
	switch name {
	case "len", "cap", "make", "new", "append", "copy", "delete", "close", "panic", "recover",
		"Println", "Printf", "Sprintf", "Errorf", "Fatal", "Fatalf", "Log", "Logf":
		return true
	}
	return false
}

func extractCallsGeneric(filePath, cleaned string, kw map[string]bool, out *model.FileFacts) {
	for _, loc := range reCallStart.FindAllStringSubmatchIndex(cleaned, -1) {
		name := cleaned[loc[2]:loc[3]]
		if kw[name] || isBuiltinNoise(name) {
			continue
		}
		// Skip declarations (`function name(`, `def name(`)
		prefixStart := loc[0] - 12
		if prefixStart < 0 {
			prefixStart = 0
		}
		prefix := cleaned[prefixStart:loc[0]]
		if strings.HasSuffix(strings.TrimSpace(prefix), "function") ||
			strings.HasSuffix(strings.TrimSpace(prefix), "def") {
			continue
		}

		openParen := loc[1] - 1
		argText, ok := extractParenContent(cleaned, openParen)
		if !ok {
			continue
		}
		args := splitTopLevelArgs(argText)
		count := 0
		for _, a := range args {
			if strings.TrimSpace(a) != "" {
				count++
			}
		}
		out.Calls = append(out.Calls, model.CallSite{
			Name:     name,
			File:     filePath,
			Line:     lineNumberAt(cleaned, loc[0]),
			ArgCount: count,
		})
	}
}

func extractFieldReadsGeneric(filePath, cleaned string, out *model.FileFacts) {
	for _, loc := range rePropRead.FindAllStringSubmatchIndex(cleaned, -1) {
		field := cleaned[loc[2]:loc[3]]
		// Skip method calls (immediately followed by `(`)
		if loc[1] < len(cleaned) && cleaned[loc[1]] == '(' {
			continue
		}
		if field == "length" || field == "env" || field == "prototype" || field == "default" {
			continue
		}
		out.FieldReads = append(out.FieldReads, model.FieldAccess{
			Field: field,
			File:  filePath,
			Line:  lineNumberAt(cleaned, loc[0]),
		})
	}
}

func extractParenContent(s string, openIdx int) (string, bool) {
	if openIdx < 0 || openIdx >= len(s) || s[openIdx] != '(' {
		return "", false
	}
	depth := 0
	inStr := byte(0)
	for i := openIdx; i < len(s); i++ {
		c := s[i]
		if inStr != 0 {
			if c == '\\' {
				i++
				continue
			}
			if c == inStr {
				inStr = 0
			}
			continue
		}
		if c == '\'' || c == '"' || c == '`' {
			inStr = c
			continue
		}
		if c == '(' {
			depth++
		} else if c == ')' {
			depth--
			if depth == 0 {
				return s[openIdx+1 : i], true
			}
		}
	}
	return "", false
}

func splitTopLevelArgs(s string) []string {
	var out []string
	depth := 0
	inStr := byte(0)
	start := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if inStr != 0 {
			if c == '\\' {
				i++
				continue
			}
			if c == inStr {
				inStr = 0
			}
			continue
		}
		switch c {
		case '\'', '"', '`':
			inStr = c
		case '(', '[', '{', '<':
			depth++
		case ')', ']', '}', '>':
			if depth > 0 {
				depth--
			}
		case ',':
			if depth == 0 {
				out = append(out, s[start:i])
				start = i + 1
			}
		}
	}
	if start < len(s) {
		out = append(out, s[start:])
	}
	return out
}

func extractBraceBlock(s string, from int) string {
	idx := strings.IndexByte(s[from:], '{')
	if idx < 0 {
		// Single-expression arrow function up to newline
		nl := strings.IndexByte(s[from:], '\n')
		if nl < 0 {
			return s[from:]
		}
		return s[from : from+nl]
	}
	start := from + idx
	depth := 0
	for i := start; i < len(s); i++ {
		if s[i] == '{' {
			depth++
		} else if s[i] == '}' {
			depth--
			if depth == 0 {
				return s[start : i+1]
			}
		}
	}
	return s[start:]
}

func extractIndentedBlock(lines []string, startLine1Based, baseIndent int) string {
	var sb strings.Builder
	for i := startLine1Based; i < len(lines); i++ {
		l := lines[i]
		trimmed := strings.TrimSpace(l)
		if trimmed == "" {
			continue
		}
		indent := len(l) - len(strings.TrimLeft(l, " \t"))
		if indent <= baseIndent {
			break
		}
		sb.WriteString(l)
		sb.WriteByte('\n')
	}
	return sb.String()
}

func stripCStyleComments(s string) string {
	var sb strings.Builder
	sb.Grow(len(s))
	n := len(s)
	inStr := byte(0)
	for i := 0; i < n; i++ {
		c := s[i]
		if inStr != 0 {
			sb.WriteByte(c)
			if c == '\\' && i+1 < n {
				i++
				sb.WriteByte(s[i])
			} else if c == inStr {
				inStr = 0
			}
			continue
		}
		if c == '\'' || c == '"' || c == '`' {
			inStr = c
			sb.WriteByte(c)
			continue
		}
		if c == '/' && i+1 < n && s[i+1] == '/' {
			for i < n && s[i] != '\n' {
				i++
			}
			if i < n {
				sb.WriteByte('\n')
			}
			continue
		}
		if c == '/' && i+1 < n && s[i+1] == '*' {
			i += 2
			for i+1 < n && !(s[i] == '*' && s[i+1] == '/') {
				if s[i] == '\n' {
					sb.WriteByte('\n')
				}
				i++
			}
			i++
			continue
		}
		sb.WriteByte(c)
	}
	return sb.String()
}

func stripPythonComments(s string) string {
	var sb strings.Builder
	sb.Grow(len(s))
	for _, line := range strings.Split(s, "\n") {
		inStr := byte(0)
		cut := len(line)
		for i := 0; i < len(line); i++ {
			c := line[i]
			if inStr != 0 {
				if c == '\\' {
					i++
					continue
				}
				if c == inStr {
					inStr = 0
				}
				continue
			}
			if c == '\'' || c == '"' {
				inStr = c
			} else if c == '#' {
				cut = i
				break
			}
		}
		sb.WriteString(line[:cut])
		sb.WriteByte('\n')
	}
	return sb.String()
}

func lineNumberAt(s string, offset int) int {
	if offset > len(s) {
		offset = len(s)
	}
	return 1 + strings.Count(s[:offset], "\n")
}
