// Package extract parses source files in Go, TypeScript/JavaScript, and Python
// to extract package/receiver-scoped function signatures, type/struct/interface fields,
// call sites with argument counts & receiver types, property reads, imports,
// per-function call edges (for transitive graph analysis), and environment variable references.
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

// ModuleStem returns a normalized stem name for a file path (e.g. "src/billing.ts" -> "billing").
func ModuleStem(filePath string) string {
	base := filepath.Base(filePath)
	ext := filepath.Ext(base)
	return strings.TrimSuffix(base, ext)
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

	pkgName := file.Name.Name
	out.Package = pkgName

	// Track imported package paths and local alias -> import path mapping
	importAlias := make(map[string]string)
	for _, imp := range file.Imports {
		impPath := strings.Trim(imp.Path.Value, `"`)
		out.Imports = append(out.Imports, impPath)
		out.ModuleImports = append(out.ModuleImports, impPath)
		alias := filepath.Base(impPath)
		if imp.Name != nil && imp.Name.Name != "_" && imp.Name.Name != "." {
			alias = imp.Name.Name
		}
		importAlias[alias] = impPath
	}

	// Collect package-level var types (e.g. `var cache Cache`)
	pkgVarTypes := make(map[string]string)
	for _, decl := range file.Decls {
		if gd, ok := decl.(*ast.GenDecl); ok && gd.Tok == token.VAR {
			for _, spec := range gd.Specs {
				if vs, ok := spec.(*ast.ValueSpec); ok {
					tName := goExprTypeName(vs.Type)
					for idx, id := range vs.Names {
						if tName != "" {
							pkgVarTypes[id.Name] = tName
						} else if idx < len(vs.Values) {
							if inferred := goInferValueType(vs.Values[idx]); inferred != "" {
								pkgVarTypes[id.Name] = inferred
							}
						}
					}
				}
			}
		}
	}

	// Extract struct type definitions
	for _, decl := range file.Decls {
		gd, ok := decl.(*ast.GenDecl)
		if !ok || gd.Tok != token.TYPE {
			continue
		}
		for _, spec := range gd.Specs {
			ts, ok := spec.(*ast.TypeSpec)
			if !ok {
				continue
			}
			if st, ok := ts.Type.(*ast.StructType); ok && st.Fields != nil {
				var fields []string
				for _, f := range st.Fields.List {
					for _, ident := range f.Names {
						fields = append(fields, ident.Name)
					}
				}
				out.Types = append(out.Types, model.TypeDef{
					Name:     ts.Name.Name,
					File:     filePath,
					Line:     fset.Position(ts.Pos()).Line,
					Language: "go",
					Package:  pkgName,
					Fields:   fields,
				})
			}
		}
	}

	// Extract functions, methods, per-function calls, and type-resolved call/field sites.
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok {
			continue
		}

		name := fn.Name.Name
		recvType := ""
		varTypes := make(map[string]string, len(pkgVarTypes)+8)
		for k, v := range pkgVarTypes {
			varTypes[k] = v
		}

		if fn.Recv != nil && len(fn.Recv.List) > 0 {
			rf := fn.Recv.List[0]
			recvType = goExprTypeName(rf.Type)
			for _, id := range rf.Names {
				if recvType != "" {
					varTypes[id.Name] = recvType
				}
			}
		}

		if fn.Type.Params != nil {
			for _, pf := range fn.Type.Params.List {
				pt := goExprTypeName(pf.Type)
				if pt != "" {
					for _, id := range pf.Names {
						varTypes[id.Name] = pt
					}
				}
			}
		}

		minArgs, maxArgs, params := goFuncArity(fn.Type.Params)
		bodyHash := ""
		var fnCalls []string
		fnCallSeen := make(map[string]bool)

		if fn.Body != nil {
			start := fset.Position(fn.Body.Pos()).Offset
			end := fset.Position(fn.Body.End()).Offset
			if start >= 0 && end <= len(content) && start <= end {
				bodyHash = hashNormalized(content[start:end])
			}

			// First collect local variable type bindings in this function body
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				switch s := n.(type) {
				case *ast.AssignStmt:
					for idx, lhs := range s.Lhs {
						id, ok := lhs.(*ast.Ident)
						if !ok || idx >= len(s.Rhs) {
							continue
						}
						if t := goInferValueType(s.Rhs[idx]); t != "" {
							varTypes[id.Name] = t
						}
					}
				case *ast.ValueSpec:
					tName := goExprTypeName(s.Type)
					for idx, id := range s.Names {
						if tName != "" {
							varTypes[id.Name] = tName
						} else if idx < len(s.Values) {
							if t := goInferValueType(s.Values[idx]); t != "" {
								varTypes[id.Name] = t
							}
						}
					}
				}
				return true
			})

			// Track SelectorExpr nodes that are the callee of a CallExpr so we don't also record them as FieldReads
			callFunSelectors := make(map[*ast.SelectorExpr]bool)
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				if ce, ok := n.(*ast.CallExpr); ok {
					if sel, ok := ce.Fun.(*ast.SelectorExpr); ok {
						callFunSelectors[sel] = true
					}
				}
				return true
			})

			ast.Inspect(fn.Body, func(n ast.Node) bool {
				switch x := n.(type) {
				case *ast.CallExpr:
					line := fset.Position(x.Pos()).Line
					fnName := ""
					qualifier := ""
					callRecvType := ""
					switch fun := x.Fun.(type) {
					case *ast.Ident:
						fnName = fun.Name
					case *ast.SelectorExpr:
						fnName = fun.Sel.Name
						if id, ok := fun.X.(*ast.Ident); ok {
							qualifier = id.Name
							if _, isPkg := importAlias[id.Name]; !isPkg {
								if vt, ok := varTypes[id.Name]; ok {
									callRecvType = vt
								}
							}
							// Detect os.Getenv("VAR") or os.LookupEnv("VAR")
							if id.Name == "os" &&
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
					}
					if fnName != "" && !isBuiltinNoise(fnName) {
						out.Calls = append(out.Calls, model.CallSite{
							Name:            fnName,
							File:            filePath,
							Line:            line,
							Language:        "go",
							Package:         pkgName,
							Qualifier:       qualifier,
							ReceiverType:    callRecvType,
							ModuleImports:   out.ModuleImports,
							ImportedSymbols: out.Imports,
							ArgCount:        len(x.Args),
						})
						if !fnCallSeen[fnName] {
							fnCallSeen[fnName] = true
							fnCalls = append(fnCalls, fnName)
						}
					}

				case *ast.SelectorExpr:
					if callFunSelectors[x] {
						return true
					}
					selName := x.Sel.Name
					if len(selName) > 0 && ast.IsExported(selName) {
						recvIdent := ""
						recvT := ""
						if id, ok := x.X.(*ast.Ident); ok {
							if _, isPkg := importAlias[id.Name]; isPkg {
								// Package-qualified constant/var, not a struct field read
								return true
							}
							recvIdent = id.Name
							if vt, ok := varTypes[id.Name]; ok {
								recvT = vt
							}
						}
						out.FieldReads = append(out.FieldReads, model.FieldAccess{
							Field:           selName,
							File:            filePath,
							Line:            fset.Position(x.Sel.Pos()).Line,
							Language:        "go",
							Package:         pkgName,
							Receiver:        recvIdent,
							ReceiverType:    recvT,
							ModuleImports:   out.ModuleImports,
							ImportedSymbols: out.Imports,
						})
					}
				}
				return true
			})
		}

		sigRe := fmt.Sprintf("func %s(%s)", name, strings.Join(params, ", "))
		if recvType != "" {
			sigRe = fmt.Sprintf("func (%s).%s(%s)", recvType, name, strings.Join(params, ", "))
		}
		out.Functions = append(out.Functions, model.FuncSig{
			Name:        name,
			File:        filePath,
			Line:        fset.Position(fn.Pos()).Line,
			Language:    "go",
			Package:     pkgName,
			Receiver:    recvType,
			MinArgs:     minArgs,
			MaxArgs:     maxArgs,
			Params:      params,
			Exported:    ast.IsExported(name),
			BodyHash:    bodyHash,
			SignatureRe: sigRe,
			Calls:       fnCalls,
		})
	}
}

func goExprTypeName(expr ast.Expr) string {
	switch t := expr.(type) {
	case *ast.Ident:
		return t.Name
	case *ast.StarExpr:
		return goExprTypeName(t.X)
	case *ast.SelectorExpr:
		return t.Sel.Name
	case *ast.IndexExpr:
		return goExprTypeName(t.X)
	}
	return ""
}

func goInferValueType(expr ast.Expr) string {
	switch v := expr.(type) {
	case *ast.CompositeLit:
		return goExprTypeName(v.Type)
	case *ast.UnaryExpr:
		if v.Op == token.AND {
			return goInferValueType(v.X)
		}
	case *ast.CallExpr:
		if id, ok := v.Fun.(*ast.Ident); ok {
			if id.Name == "new" && len(v.Args) == 1 {
				return goExprTypeName(v.Args[0])
			}
			if strings.HasPrefix(id.Name, "New") && len(id.Name) > 3 {
				return strings.TrimPrefix(id.Name, "New")
			}
		}
		if sel, ok := v.Fun.(*ast.SelectorExpr); ok {
			if strings.HasPrefix(sel.Sel.Name, "New") && len(sel.Sel.Name) > 3 {
				return strings.TrimPrefix(sel.Sel.Name, "New")
			}
		}
	}
	return ""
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
	reTSFuncHead  = regexp.MustCompile(`(?m)^[ \t]*(export\s+)?(?:async\s+)?function\s+([A-Za-z_]\w*)\s*(?:<[^>]*>)?\s*\(`)
	reTSArrowHead = regexp.MustCompile(`(?m)^[ \t]*(export\s+)?(?:const|let|var)\s+([A-Za-z_]\w*)\s*=\s*(?:async\s+)?(?:<[^>]*>)?\s*\(`)
	reTSIface     = regexp.MustCompile(`(?m)^[ \t]*(?:export\s+)?(?:interface|type|class)\s+([A-Za-z_]\w*)[^{]*\{`)
	reTSClass     = regexp.MustCompile(`(?m)^[ \t]*(?:export\s+)?class\s+([A-Za-z_]\w*)[^{]*\{`)
	reTSMethod    = regexp.MustCompile(`(?m)^[ \t]+(?:(?:public|private|protected|static|async|readonly)\s+)*([A-Za-z_]\w*)\s*(?:<[^>]*>)?\s*\(`)
	reTSField     = regexp.MustCompile(`^\s*(?:readonly\s+|public\s+|private\s+)?([A-Za-z_]\w*)\??\s*[:=]`)
	reTSEnv       = regexp.MustCompile(`(?:process\.env|import\.meta\.env)\.([A-Z][A-Z0-9_]{1,})`)
	reTSImport    = regexp.MustCompile(`(?m)^[ \t]*import\s+\{([^}]+)\}\s+from\s+['"]([^'"]+)['"]`)
	reTSImportDef = regexp.MustCompile(`(?m)^[ \t]*import\s+(?:\*\s+as\s+)?([A-Za-z_]\w*)\s+from\s+['"]([^'"]+)['"]`)
	reTSTypeBind  = regexp.MustCompile(`\b([A-Za-z_]\w*)\s*\??\s*:\s*([A-Z][A-Za-z0-9_]*)`)
	rePropRead    = regexp.MustCompile(`\b([A-Za-z_]\w*)\.([A-Za-z_]\w*)\b`)
	reCallStart   = regexp.MustCompile(`(?:([A-Za-z_]\w*)\.)?\b([A-Za-z_]\w*)\s*\(`)
)

func extractTS(filePath, content string, out *model.FileFacts) {
	cleaned := stripCStyleComments(content)
	modPkg := ModuleStem(filePath)
	out.Package = modPkg

	// Imports (named + default/namespace)
	for _, m := range reTSImport.FindAllStringSubmatch(cleaned, -1) {
		out.ModuleImports = append(out.ModuleImports, m[2])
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
	for _, m := range reTSImportDef.FindAllStringSubmatch(cleaned, -1) {
		out.ModuleImports = append(out.ModuleImports, m[2])
		if m[1] != "" {
			out.Imports = append(out.Imports, m[1])
		}
	}

	// Collect lightweight variable -> TypeName bindings from TS type annotations (`account: UserAccount`)
	varTypes := make(map[string]string)
	for _, m := range reTSTypeBind.FindAllStringSubmatch(cleaned, -1) {
		varTypes[m[1]] = m[2]
	}

	// Functions (`function foo(...)`, including multiline params and nested parens/destructured params)
	for _, loc := range reTSFuncHead.FindAllStringSubmatchIndex(cleaned, -1) {
		exported := loc[2] != -1 && loc[3] > loc[2]
		name := cleaned[loc[4]:loc[5]]
		openParen := loc[1] - 1
		rawParams, closeIdx, ok := extractParenContentWithEnd(cleaned, openParen)
		if !ok {
			continue
		}
		line := lineNumberAt(cleaned, loc[0])
		minA, maxA, params := parseJSParams(rawParams)
		body := extractBraceBlock(cleaned, closeIdx+1)
		out.Functions = append(out.Functions, model.FuncSig{
			Name:        name,
			File:        filePath,
			Line:        line,
			Language:    "typescript",
			Package:     modPkg,
			MinArgs:     minA,
			MaxArgs:     maxA,
			Params:      params,
			Exported:    exported,
			BodyHash:    hashNormalized(body),
			SignatureRe: fmt.Sprintf("function %s(%s)", name, strings.Join(params, ", ")),
			Calls:       extractCallNamesGeneric(body, tsKeywords),
		})
	}

	// Arrow functions (`export const foo = (...) => { ... }`)
	for _, loc := range reTSArrowHead.FindAllStringSubmatchIndex(cleaned, -1) {
		exported := loc[2] != -1 && loc[3] > loc[2]
		name := cleaned[loc[4]:loc[5]]
		openParen := loc[1] - 1
		rawParams, closeIdx, ok := extractParenContentWithEnd(cleaned, openParen)
		if !ok {
			continue
		}
		// Ensure `=>` follows the parameter list (skipping optional return type)
		afterClose := cleaned[closeIdx+1:]
		arrowIdx := strings.Index(afterClose, "=>")
		nlIdx := strings.IndexByte(afterClose, '{')
		if arrowIdx < 0 || (nlIdx >= 0 && nlIdx < arrowIdx && !strings.Contains(afterClose[:arrowIdx], ":")) {
			continue
		}
		if arrowIdx > 120 {
			continue
		}
		line := lineNumberAt(cleaned, loc[0])
		minA, maxA, params := parseJSParams(rawParams)
		body := extractBraceBlock(cleaned, closeIdx+1+arrowIdx+2)
		out.Functions = append(out.Functions, model.FuncSig{
			Name:        name,
			File:        filePath,
			Line:        line,
			Language:    "typescript",
			Package:     modPkg,
			MinArgs:     minA,
			MaxArgs:     maxA,
			Params:      params,
			Exported:    exported,
			BodyHash:    hashNormalized(body),
			SignatureRe: fmt.Sprintf("const %s = (%s) =>", name, strings.Join(params, ", ")),
			Calls:       extractCallNamesGeneric(body, tsKeywords),
		})
	}

	// Class methods (scoped by Receiver = className)
	for _, loc := range reTSClass.FindAllStringSubmatchIndex(cleaned, -1) {
		clsName := cleaned[loc[2]:loc[3]]
		blockStart := loc[1] - 1
		block := extractBraceBlock(cleaned, blockStart)
		if len(block) < 2 {
			continue
		}
		inner := block[1 : len(block)-1]
		for _, mloc := range reTSMethod.FindAllStringSubmatchIndex(inner, -1) {
			mName := inner[mloc[2]:mloc[3]]
			if tsKeywords[mName] || mName == "constructor" {
				continue
			}
			openParen := mloc[1] - 1
			rawParams, closeIdx, ok := extractParenContentWithEnd(inner, openParen)
			if !ok {
				continue
			}
			// Verify a `{` follows the method signature
			rest := strings.TrimSpace(inner[closeIdx+1:])
			if !strings.HasPrefix(rest, "{") && !strings.HasPrefix(rest, ":") {
				continue
			}
			minA, maxA, params := parseJSParams(rawParams)
			body := extractBraceBlock(inner, closeIdx+1)
			out.Functions = append(out.Functions, model.FuncSig{
				Name:        mName,
				File:        filePath,
				Line:        lineNumberAt(cleaned, blockStart+1+mloc[0]),
				Language:    "typescript",
				Package:     modPkg,
				Receiver:    clsName,
				MinArgs:     minA,
				MaxArgs:     maxA,
				Params:      params,
				Exported:    true,
				BodyHash:    hashNormalized(body),
				SignatureRe: fmt.Sprintf("%s.%s(%s)", clsName, mName, strings.Join(params, ", ")),
				Calls:       extractCallNamesGeneric(body, tsKeywords),
			})
		}
	}

	// Interfaces / Types / Classes fields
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
				Name:     typeName,
				File:     filePath,
				Line:     line,
				Language: "typescript",
				Package:  modPkg,
				Fields:   fields,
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
	extractCallsGeneric(filePath, "typescript", modPkg, cleaned, tsKeywords, varTypes, out)
	extractFieldReadsGeneric(filePath, "typescript", modPkg, cleaned, varTypes, out)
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
		// Check optionality only at top level (outside `{...}` destructuring or `<...>`,
		// and ignore `=>` inside TS function types like `cb: (ev: Event) => void`).
		isOpt := hasTopLevelAssign(p)
		colonIdx := indexTopLevelChar(p, ':')
		head := p
		if colonIdx >= 0 {
			head = strings.TrimSpace(p[:colonIdx])
		} else if eqIdx := indexTopLevelAssign(p); eqIdx >= 0 {
			head = strings.TrimSpace(p[:eqIdx])
		}
		if strings.HasSuffix(head, "?") {
			isOpt = true
			head = strings.TrimSuffix(head, "?")
		}
		namePart := strings.TrimSpace(head)
		if strings.HasPrefix(namePart, "{") && strings.HasSuffix(namePart, "}") {
			namePart = "{...}"
		}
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
	rePyDefHead    = regexp.MustCompile(`(?m)^([ \t]*)(?:async\s+)?def\s+([A-Za-z_]\w*)\s*\(`)
	rePyClass      = regexp.MustCompile(`(?m)^([ \t]*)class\s+([A-Za-z_]\w*)`)
	rePyField      = regexp.MustCompile(`^\s+([A-Za-z_]\w*)\s*:`)
	rePyEnv        = regexp.MustCompile(`(?:os\.getenv|os\.environ\.get|os\.environ\[)\s*\(?\s*['"]([A-Z][A-Z0-9_]{1,})['"]`)
	rePyFromImport = regexp.MustCompile(`(?m)^[ \t]*from\s+([\w.]+)\s+import\s+(.+)$`)
	rePyImportMod  = regexp.MustCompile(`(?m)^[ \t]*import\s+([\w.]+)(?:\s+as\s+([A-Za-z_]\w*))?`)
	rePyTypeBind   = regexp.MustCompile(`\b([A-Za-z_]\w*)\s*:\s*([A-Z][A-Za-z0-9_]*)`)
)

func extractPython(filePath, content string, out *model.FileFacts) {
	lines := strings.Split(content, "\n")
	cleaned := stripPythonComments(content)
	modPkg := ModuleStem(filePath)
	out.Package = modPkg

	for _, m := range rePyFromImport.FindAllStringSubmatch(cleaned, -1) {
		out.ModuleImports = append(out.ModuleImports, m[1])
		for _, sym := range strings.Split(m[2], ",") {
			s := strings.TrimSpace(strings.Trim(sym, "()"))
			if idx := strings.Index(s, " as "); idx >= 0 {
				s = strings.TrimSpace(s[:idx])
			}
			if s != "" && s != "*" {
				out.Imports = append(out.Imports, s)
			}
		}
	}
	for _, m := range rePyImportMod.FindAllStringSubmatch(cleaned, -1) {
		out.ModuleImports = append(out.ModuleImports, m[1])
		if m[2] != "" {
			out.Imports = append(out.Imports, m[2])
		} else {
			parts := strings.Split(m[1], ".")
			out.Imports = append(out.Imports, parts[len(parts)-1])
		}
	}

	varTypes := make(map[string]string)
	for _, m := range rePyTypeBind.FindAllStringSubmatch(cleaned, -1) {
		varTypes[m[1]] = m[2]
	}

	// Track class line ranges so indented `def` inside a class records Receiver = clsName
	type classSpan struct {
		name      string
		startLine int
		endLine   int
		indent    int
	}
	var classes []classSpan

	for _, loc := range rePyClass.FindAllStringSubmatchIndex(cleaned, -1) {
		indent := len(cleaned[loc[2]:loc[3]])
		clsName := cleaned[loc[4]:loc[5]]
		line := lineNumberAt(cleaned, loc[0])
		block, endLine := extractIndentedBlockWithEnd(lines, line, indent)
		classes = append(classes, classSpan{name: clsName, startLine: line, endLine: endLine, indent: indent})

		var fields []string
		for _, bl := range strings.Split(block, "\n") {
			if fm := rePyField.FindStringSubmatch(bl); len(fm) == 2 {
				fields = append(fields, fm[1])
			}
		}
		if len(fields) > 0 {
			out.Types = append(out.Types, model.TypeDef{
				Name:     clsName,
				File:     filePath,
				Line:     line,
				Language: "python",
				Package:  modPkg,
				Fields:   fields,
			})
		}
	}

	// Functions (supports multiline parameter lists and nested parens/defaults)
	for _, loc := range rePyDefHead.FindAllStringSubmatchIndex(cleaned, -1) {
		indent := len(cleaned[loc[2]:loc[3]])
		name := cleaned[loc[4]:loc[5]]
		openParen := loc[1] - 1
		rawParams, closeIdx, ok := extractParenContentWithEnd(cleaned, openParen)
		if !ok {
			continue
		}
		line := lineNumberAt(cleaned, loc[0])
		sigEndLine := lineNumberAt(cleaned, closeIdx)
		minA, maxA, params := parsePyParams(rawParams)
		body, _ := extractIndentedBlockWithEnd(lines, sigEndLine, indent)

		recv := ""
		for _, cs := range classes {
			if line > cs.startLine && line <= cs.endLine && indent > cs.indent {
				recv = cs.name
			}
		}
		sigRe := fmt.Sprintf("def %s(%s)", name, strings.Join(params, ", "))
		if recv != "" {
			sigRe = fmt.Sprintf("def %s.%s(%s)", recv, name, strings.Join(params, ", "))
		}

		out.Functions = append(out.Functions, model.FuncSig{
			Name:        name,
			File:        filePath,
			Line:        line,
			Language:    "python",
			Package:     modPkg,
			Receiver:    recv,
			MinArgs:     minA,
			MaxArgs:     maxA,
			Params:      params,
			Exported:    !strings.HasPrefix(name, "_"),
			BodyHash:    hashNormalized(body),
			SignatureRe: sigRe,
			Calls:       extractCallNamesGeneric(body, pyKeywords),
		})
	}

	// Env vars
	for _, loc := range rePyEnv.FindAllStringSubmatchIndex(cleaned, -1) {
		out.EnvVars = append(out.EnvVars, model.EnvRef{
			Name: cleaned[loc[2]:loc[3]],
			File: filePath,
			Line: lineNumberAt(cleaned, loc[0]),
		})
	}

	extractCallsGeneric(filePath, "python", modPkg, cleaned, pyKeywords, varTypes, out)
	extractFieldReadsGeneric(filePath, "python", modPkg, cleaned, varTypes, out)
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
		isOpt := hasTopLevelChar(p, '=')
		head := p
		if idx := indexTopLevelChar(head, ':'); idx >= 0 {
			head = head[:idx]
		}
		if idx := indexTopLevelChar(head, '='); idx >= 0 {
			head = head[:idx]
		}
		namePart := strings.TrimSpace(head)
		if namePart == "self" || namePart == "cls" {
			continue
		}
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

func extractCallNamesGeneric(body string, kw map[string]bool) []string {
	var names []string
	seen := make(map[string]bool)
	for _, loc := range reCallStart.FindAllStringSubmatchIndex(body, -1) {
		name := body[loc[4]:loc[5]]
		if kw[name] || isBuiltinNoise(name) || seen[name] {
			continue
		}
		seen[name] = true
		names = append(names, name)
	}
	return names
}

func extractCallsGeneric(
	filePath, lang, modPkg, cleaned string,
	kw map[string]bool,
	varTypes map[string]string,
	out *model.FileFacts,
) {
	for _, loc := range reCallStart.FindAllStringSubmatchIndex(cleaned, -1) {
		qualifier := ""
		if loc[2] != -1 && loc[3] > loc[2] {
			qualifier = cleaned[loc[2]:loc[3]]
		}
		name := cleaned[loc[4]:loc[5]]
		if kw[name] || isBuiltinNoise(name) {
			continue
		}
		// Skip declarations (`function name(`, `def name(`)
		prefixStart := loc[0] - 16
		if prefixStart < 0 {
			prefixStart = 0
		}
		prefix := cleaned[prefixStart:loc[0]]
		trimmedPrefix := strings.TrimSpace(prefix)
		if strings.HasSuffix(trimmedPrefix, "function") ||
			strings.HasSuffix(trimmedPrefix, "def") ||
			strings.HasSuffix(trimmedPrefix, "class") {
			continue
		}

		openParen := loc[1] - 1
		argText, _, ok := extractParenContentWithEnd(cleaned, openParen)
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
		recvType := ""
		if qualifier != "" {
			if vt, ok := varTypes[qualifier]; ok {
				recvType = vt
			}
		}
		out.Calls = append(out.Calls, model.CallSite{
			Name:            name,
			File:            filePath,
			Line:            lineNumberAt(cleaned, loc[0]),
			Language:        lang,
			Package:         modPkg,
			Qualifier:       qualifier,
			ReceiverType:    recvType,
			ModuleImports:   out.ModuleImports,
			ImportedSymbols: out.Imports,
			ArgCount:        count,
		})
	}
}

func extractFieldReadsGeneric(
	filePath, lang, modPkg, cleaned string,
	varTypes map[string]string,
	out *model.FileFacts,
) {
	for _, loc := range rePropRead.FindAllStringSubmatchIndex(cleaned, -1) {
		recv := cleaned[loc[2]:loc[3]]
		field := cleaned[loc[4]:loc[5]]
		// Skip method calls (immediately followed by `(`)
		if loc[1] < len(cleaned) && cleaned[loc[1]] == '(' {
			continue
		}
		if field == "length" || field == "env" || field == "prototype" || field == "default" {
			continue
		}
		recvType := varTypes[recv]
		out.FieldReads = append(out.FieldReads, model.FieldAccess{
			Field:           field,
			File:            filePath,
			Line:            lineNumberAt(cleaned, loc[0]),
			Language:        lang,
			Package:         modPkg,
			Receiver:        recv,
			ReceiverType:    recvType,
			ModuleImports:   out.ModuleImports,
			ImportedSymbols: out.Imports,
		})
	}
}

func extractParenContentWithEnd(s string, openIdx int) (string, int, bool) {
	if openIdx < 0 || openIdx >= len(s) || s[openIdx] != '(' {
		return "", -1, false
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
				return s[openIdx+1 : i], i, true
			}
		}
	}
	return "", -1, false
}

func indexTopLevelChar(s string, target byte) int {
	depth := 0
	inStr := byte(0)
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
		default:
			if depth == 0 && c == target {
				return i
			}
		}
	}
	return -1
}

func hasTopLevelChar(s string, target byte) bool {
	return indexTopLevelChar(s, target) >= 0
}

func indexTopLevelAssign(s string) int {
	depth := 0
	inStr := byte(0)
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
		case '=':
			if depth == 0 {
				if i+1 < len(s) && (s[i+1] == '>' || s[i+1] == '=') {
					i++
					continue
				}
				return i
			}
		}
	}
	return -1
}

func hasTopLevelAssign(s string) bool {
	return indexTopLevelAssign(s) >= 0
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
	if from < 0 || from >= len(s) {
		return ""
	}
	idx := strings.IndexByte(s[from:], '{')
	if idx < 0 {
		nl := strings.IndexByte(s[from:], '\n')
		if nl < 0 {
			return s[from:]
		}
		return s[from : from+nl]
	}
	start := from + idx
	depth := 0
	inStr := byte(0)
	for i := start; i < len(s); i++ {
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
		if c == '{' {
			depth++
		} else if c == '}' {
			depth--
			if depth == 0 {
				return s[start : i+1]
			}
		}
	}
	return s[start:]
}

func extractIndentedBlockWithEnd(lines []string, startLine1Based, baseIndent int) (string, int) {
	var sb strings.Builder
	endLine := startLine1Based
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
		endLine = i + 1
	}
	return sb.String(), endLine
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
