package main

import (
	"bytes"
	"flag"
	"fmt"
	"go/ast"
	"go/format"
	"go/parser"
	"go/token"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"
)

type FieldType int

const (
	TypePrimitive FieldType = iota
	TypeString
	TypeBytes
	TypeSlicePrimitive
	TypeSliceString
	TypeAny
	TypeStructPtr
)

type FieldInfo struct {
	Name     string
	TypeStr  string
	BaseType string // Used for slices e.g. "int" for "[]int"
	Kind     FieldType
	Size     int // size of primitive type in bytes
}

type StructInfo struct {
	Name   string
	Fields []FieldInfo
}

func main() {
	var inputDir = flag.String("dir", ".", "Directory to parse Go files")
	var outputFile = flag.String("out", "litz_gen_test.go", "Output generated file name")
	flag.Parse()

	absDir, err := filepath.Abs(*inputDir)
	if err != nil {
		log.Fatalf("Failed to resolve absolute path: %v", err)
	}

	packageName, structs, err := parseDir(absDir)
	if err != nil {
		log.Fatalf("Parsing error: %v", err)
	}

	if len(structs) == 0 {
		fmt.Printf("No structs marked with //litz:generate found in %s\n", absDir)
		return
	}

	code, err := generateCode(packageName, structs)
	if err != nil {
		log.Fatalf("Code generation error: %v", err)
	}

	outPath := filepath.Join(absDir, *outputFile)
	err = os.WriteFile(outPath, code, 0644)
	if err != nil {
		log.Fatalf("Failed to write generated file: %v", err)
	}

	fmt.Printf("Successfully generated Litz serialization code for %d structs in %s\n", len(structs), outPath)
}

var primitiveTypes = map[string]int{
	"int":     8,
	"int64":   8,
	"uint64":  8,
	"uintptr": 8,
	"float64": 8,
	"int32":   4,
	"uint32":  4,
	"float32": 4,
	"int16":   2,
	"uint16":  2,
	"int8":    1,
	"uint8":   1,
	"byte":    1,
	"bool":    1,
}

type TypeEnv struct {
	primitives map[string]int
	structs    map[string]bool
}

func buildTypeEnv(pkgs map[string]*ast.Package) TypeEnv {
	env := TypeEnv{
		primitives: make(map[string]int),
		structs:    make(map[string]bool),
	}
	for k, v := range primitiveTypes {
		env.primitives[k] = v
	}

	var pkgNames []string
	for name := range pkgs {
		pkgNames = append(pkgNames, name)
	}
	sort.Strings(pkgNames)

	rawAliases := make(map[string]string)
	for _, pName := range pkgNames {
		pkg := pkgs[pName]
		var fileNames []string
		for fname := range pkg.Files {
			fileNames = append(fileNames, fname)
		}
		sort.Strings(fileNames)

		for _, fname := range fileNames {
			file := pkg.Files[fname]
			if isGeneratedFile(file) {
				continue
			}
			for _, decl := range file.Decls {
				genDecl, ok := decl.(*ast.GenDecl)
				if !ok || genDecl.Tok != token.TYPE {
					continue
				}
				for _, spec := range genDecl.Specs {
					typeSpec, ok := spec.(*ast.TypeSpec)
					if !ok {
						continue
					}
					name := typeSpec.Name.Name
					switch t := typeSpec.Type.(type) {
					case *ast.StructType:
						env.structs[name] = true
					case *ast.Ident:
						rawAliases[name] = t.Name
					}
				}
			}
		}
	}

	// Resolve alias chains deterministically
	var aliasKeys []string
	for alias := range rawAliases {
		aliasKeys = append(aliasKeys, alias)
	}
	sort.Strings(aliasKeys)

	changed := true
	for changed {
		changed = false
		for _, alias := range aliasKeys {
			target := rawAliases[alias]
			if _, exists := env.primitives[alias]; !exists {
				if size, ok := env.primitives[target]; ok {
					env.primitives[alias] = size
					changed = true
				}
			}
		}
	}

	return env
}

func parseDir(dir string) (string, []StructInfo, error) {
	fset := token.NewFileSet()
	pkgs, err := parser.ParseDir(fset, dir, nil, parser.ParseComments)
	if err != nil {
		return "", nil, err
	}
	return parsePackages(pkgs)
}

func parsePackages(pkgs map[string]*ast.Package) (string, []StructInfo, error) {
	env := buildTypeEnv(pkgs)
	var packageName string
	var structs []StructInfo

	var pkgNames []string
	for name := range pkgs {
		pkgNames = append(pkgNames, name)
	}
	sort.Strings(pkgNames)

	for _, pName := range pkgNames {
		pkg := pkgs[pName]
		var fileNames []string
		for fname := range pkg.Files {
			fileNames = append(fileNames, fname)
		}
		sort.Strings(fileNames)

		for _, fname := range fileNames {
			file := pkg.Files[fname]
			for _, decl := range file.Decls {
				genDecl, ok := decl.(*ast.GenDecl)
				if !ok || genDecl.Tok != token.TYPE {
					continue
				}

				// Check if declaration has the trigger comment
				hasTrigger := false
				if genDecl.Doc != nil {
					for _, comment := range genDecl.Doc.List {
						if strings.Contains(comment.Text, "//litz:generate") {
							hasTrigger = true
							break
						}
					}
				}

				if !hasTrigger {
					continue
				}

				if packageName != "" && packageName != pkg.Name {
					return "", nil, fmt.Errorf("multiple packages with //litz:generate found (%s and %s); specify a single package", packageName, pkg.Name)
				}
				packageName = pkg.Name

				for _, spec := range genDecl.Specs {
					typeSpec, ok := spec.(*ast.TypeSpec)
					if !ok {
						continue
					}

					structType, ok := typeSpec.Type.(*ast.StructType)
					if !ok {
						continue
					}

					info := StructInfo{
						Name: typeSpec.Name.Name,
					}

					for _, field := range structType.Fields.List {
						if len(field.Names) == 0 {
							return "", nil, fmt.Errorf("struct %s contains an embedded field which is unsupported", info.Name)
						}

						for _, name := range field.Names {
							fieldInfo, err := parseField(info.Name, name.Name, field.Type, env)
							if err != nil {
								return "", nil, err
							}
							info.Fields = append(info.Fields, fieldInfo)
						}
					}

					structs = append(structs, info)
				}
			}
		}
	}

	if err := validateStructs(structs, env); err != nil {
		return "", nil, err
	}

	return packageName, structs, nil
}

func parseField(structName, name string, expr ast.Expr, env TypeEnv) (FieldInfo, error) {
	switch t := expr.(type) {
	case *ast.Ident:
		typeStr := t.Name
		if size, ok := env.primitives[typeStr]; ok {
			return FieldInfo{Name: name, TypeStr: typeStr, Kind: TypePrimitive, Size: size}, nil
		}
		if typeStr == "string" {
			return FieldInfo{Name: name, TypeStr: "string", Kind: TypeString}, nil
		}
		if typeStr == "any" {
			return FieldInfo{Name: name, TypeStr: "any", Kind: TypeAny}, nil
		}
		if env.structs[typeStr] {
			return FieldInfo{}, fmt.Errorf("struct %s: field %q has non-pointer struct type %q (use pointer *%s with //litz:generate)", structName, name, typeStr, typeStr)
		}
		return FieldInfo{}, fmt.Errorf("struct %s: field %q has unsupported type %q (unknown or pointer-bearing type not permitted)", structName, name, typeStr)

	case *ast.InterfaceType:
		if t.Methods == nil || len(t.Methods.List) == 0 {
			return FieldInfo{Name: name, TypeStr: "any", Kind: TypeAny}, nil
		}
		return FieldInfo{}, fmt.Errorf("struct %s: field %q has non-empty interface type (only 'any' or 'interface{}' is supported)", structName, name)

	case *ast.ArrayType:
		if t.Len != nil {
			return FieldInfo{}, fmt.Errorf("struct %s: field %q has fixed-size array type (arrays are unsupported; use slice)", structName, name)
		}
		eltIdent, ok := t.Elt.(*ast.Ident)
		if !ok {
			return FieldInfo{}, fmt.Errorf("struct %s: field %q has unsupported slice element type %T (only slices of primitives or strings are supported)", structName, name, t.Elt)
		}
		baseType := eltIdent.Name
		if baseType == "byte" {
			return FieldInfo{Name: name, TypeStr: "[]byte", BaseType: "byte", Kind: TypeBytes}, nil
		}
		if baseType == "string" {
			return FieldInfo{Name: name, TypeStr: "[]string", BaseType: "string", Kind: TypeSliceString}, nil
		}
		if size, ok := env.primitives[baseType]; ok {
			return FieldInfo{Name: name, TypeStr: "[]" + baseType, BaseType: baseType, Kind: TypeSlicePrimitive, Size: size}, nil
		}
		if baseType == "any" {
			return FieldInfo{}, fmt.Errorf("struct %s: field %q has unsupported slice type '[]any' (heterogeneous slices are unsupported)", structName, name)
		}
		if env.structs[baseType] {
			return FieldInfo{}, fmt.Errorf("struct %s: field %q has unsupported slice of structs '[]%s'", structName, name, baseType)
		}
		return FieldInfo{}, fmt.Errorf("struct %s: field %q has unsupported slice element type %q", structName, name, baseType)

	case *ast.StarExpr:
		structIdent, ok := t.X.(*ast.Ident)
		if !ok {
			return FieldInfo{}, fmt.Errorf("struct %s: field %q has unsupported pointer expression %T", structName, name, t.X)
		}
		target := structIdent.Name
		if _, isPrim := env.primitives[target]; isPrim || target == "string" || target == "any" || target == "byte" {
			return FieldInfo{}, fmt.Errorf("struct %s: field %q has pointer to primitive type '*%s' (only pointers to //litz:generate structs are supported)", structName, name, target)
		}
		if !env.structs[target] {
			return FieldInfo{}, fmt.Errorf("struct %s: field %q references '%s', which is not a known struct in the package", structName, name, target)
		}
		return FieldInfo{Name: name, TypeStr: "*" + target, BaseType: target, Kind: TypeStructPtr}, nil

	default:
		return FieldInfo{}, fmt.Errorf("struct %s: field %q has unsupported type %T (maps, channels, functions, and selector types are unsupported)", structName, name, expr)
	}
}

func validateStructs(structs []StructInfo, env TypeEnv) error {
	structMap := make(map[string]bool)
	mirrorOf := make(map[string]string)
	for _, s := range structs {
		if structMap[s.Name] {
			return fmt.Errorf("duplicate struct %q marked with //litz:generate", s.Name)
		}
		structMap[s.Name] = true
		mirror := mirrorNameFor(s.Name)
		if prev, ok := mirrorOf[mirror]; ok {
			return fmt.Errorf("structs %q and %q both map to mirror type %q; rename one of them", prev, s.Name, mirror)
		}
		mirrorOf[mirror] = s.Name
		if env.structs[mirror] {
			return fmt.Errorf("mirror type %q for struct %q collides with existing type %q in package; rename the existing type", mirror, s.Name, mirror)
		}
	}
	for _, s := range structs {
		for _, f := range s.Fields {
			if f.Kind == TypeStructPtr {
				if !structMap[f.BaseType] {
					return fmt.Errorf("struct %s references %s, but %s is not marked with //litz:generate", s.Name, f.BaseType, f.BaseType)
				}
			}
		}
	}
	return nil
}

func generateCode(pkgName string, structs []StructInfo) ([]byte, error) {
	var buf bytes.Buffer

	fmt.Fprintf(&buf, "//go:build amd64 || arm64 || mips64le || ppc64le || riscv64 || loong64\n\n// Code generated by litz-gen. DO NOT EDIT.\npackage %s\n\n", pkgName)
	buf.WriteString("import (\n")
	buf.WriteString("\t\"strings\"\n")
	buf.WriteString("\t\"unsafe\"\n")
	if pkgName != "litz" {
		buf.WriteString("\n\t\"github.com/cuprite-io/litz\"\n")
	}
	buf.WriteString(")\n\n")

	prefix := ""
	if pkgName != "litz" {
		prefix = "litz."
	}

	for _, s := range structs {
		mirrorName := mirrorNameFor(s.Name)
		fp := layoutFingerprint(s)

		// 1. Generate the Mirror Struct
		fmt.Fprintf(&buf, "// %s is the GC-safe layout mirror for %s\n", mirrorName, s.Name)
		fmt.Fprintf(&buf, "type %s struct {\n", mirrorName)
		for _, f := range s.Fields {
			switch f.Kind {
			case TypePrimitive:
				fmt.Fprintf(&buf, "\t%s %s\n", f.Name, f.TypeStr)
			case TypeString:
				fmt.Fprintf(&buf, "\t%s struct { offset uintptr; length int }\n", f.Name)
			case TypeAny:
				fmt.Fprintf(&buf, "\t%s struct { offset uintptr; length uint32; valType uint32 }\n", f.Name)
			case TypeBytes, TypeSlicePrimitive, TypeSliceString:
				// Capacity slot retained so the mirror layout-matches a Go slice header;
				// it is never written on the wire (zero-initialized) to keep encodings
				// a function of the logical value only. Removal is deferred to the
				// next wire-format version.
				fmt.Fprintf(&buf, "\t%s struct { offset uintptr; length int; capacity int }\n", f.Name)
			case TypeStructPtr:
				fmt.Fprintf(&buf, "\t%s uintptr\n", f.Name)
			}
		}
		buf.WriteString("}\n\n")

		// Add Compile-Time size assertions to verify structural layout matches between user type and mirror type
		buf.WriteString("// Compile-time size assertions to guarantee layout identity\n")
		fmt.Fprintf(&buf, "var _ [int(unsafe.Sizeof(%s{})) - int(unsafe.Sizeof(%s{}))]byte\n", s.Name, mirrorName)
		fmt.Fprintf(&buf, "var _ [int(unsafe.Sizeof(%s{})) - int(unsafe.Sizeof(%s{}))]byte\n", mirrorName, s.Name)
		for _, f := range s.Fields {
			fmt.Fprintf(&buf, "var _ [int(unsafe.Offsetof(%s{}.%s)) - int(unsafe.Offsetof(%s{}.%s))]byte\n", s.Name, f.Name, mirrorName, f.Name)
			fmt.Fprintf(&buf, "var _ [int(unsafe.Offsetof(%s{}.%s)) - int(unsafe.Offsetof(%s{}.%s))]byte\n", mirrorName, f.Name, s.Name, f.Name)
		}
		buf.WriteString("\n")

		// 2. Generate Marshal Method
		fmt.Fprintf(&buf, "// Marshal%s serializes %s into buf using SBC-IPR.\n", s.Name, s.Name)
		fmt.Fprintf(&buf, "func Marshal%s(u *%s, buf []byte) ([]byte, error) {\n", s.Name, s.Name)
		fmt.Fprintf(&buf, "\treturn marshal%sWithDepth(u, buf, 0)\n", s.Name)
		buf.WriteString("}\n\n")

		fmt.Fprintf(&buf, "func marshal%sWithDepth(u *%s, buf []byte, depth int) ([]byte, error) {\n", s.Name, s.Name)
		fmt.Fprintf(&buf, "\tif u == nil {\n\t\treturn nil, %sErrNilSource\n\t}\n", prefix)
		fmt.Fprintf(&buf, "\tif depth > %sDefaultMaxDepth {\n", prefix)
		fmt.Fprintf(&buf, "\t\treturn nil, %sErrMaxDepthExceeded\n", prefix)
		buf.WriteString("\t}\n")
		fmt.Fprintf(&buf, "\tfixedSize := int(unsafe.Sizeof(%s{}))\n", mirrorName)
		buf.WriteString("\ttotalSize := 8 + fixedSize\n\n")

		// Calculate sizes of variable fields
		for _, f := range s.Fields {
			switch f.Kind {
			case TypeString:
				fmt.Fprintf(&buf, "\t%sLen := len(u.%s)\n", f.Name, f.Name)
				fmt.Fprintf(&buf, "\tif %sLen > 0 {\n", f.Name)
				fmt.Fprintf(&buf, "\t\tif totalSize + 7 < totalSize { return nil, %sErrSizeOverflow }\n", prefix)
				buf.WriteString("\t\ttotalSize = (totalSize + 7) &^ 7\n")
				fmt.Fprintf(&buf, "\t\tif totalSize + %sLen < totalSize { return nil, %sErrSizeOverflow }\n", f.Name, prefix)
				fmt.Fprintf(&buf, "\ttotalSize += %sLen\n", f.Name)
				buf.WriteString("\t}\n")
			case TypeBytes:
				fmt.Fprintf(&buf, "\t%sLen := len(u.%s)\n", f.Name, f.Name)
				fmt.Fprintf(&buf, "\tif %sLen > 0 {\n", f.Name)
				fmt.Fprintf(&buf, "\t\tif totalSize + 7 < totalSize { return nil, %sErrSizeOverflow }\n", prefix)
				buf.WriteString("\t\ttotalSize = (totalSize + 7) &^ 7\n")
				fmt.Fprintf(&buf, "\t\tif totalSize + %sLen < totalSize { return nil, %sErrSizeOverflow }\n", f.Name, prefix)
				fmt.Fprintf(&buf, "\ttotalSize += %sLen\n", f.Name)
				buf.WriteString("\t}\n")
			case TypeSlicePrimitive:
				fmt.Fprintf(&buf, "\t%sLen := len(u.%s)\n", f.Name, f.Name)
				fmt.Fprintf(&buf, "\tvar %sDummy %s\n", f.Name, f.BaseType)
				fmt.Fprintf(&buf, "\tif %sLen > 0 {\n", f.Name)
				fmt.Fprintf(&buf, "\t\t%sSize := %sLen * int(unsafe.Sizeof(%sDummy))\n", f.Name, f.Name, f.Name)
				fmt.Fprintf(&buf, "\t\tif %sSize / %sLen != int(unsafe.Sizeof(%sDummy)) { return nil, %sErrSizeOverflow }\n", f.Name, f.Name, f.Name, prefix)
				fmt.Fprintf(&buf, "\t\tif totalSize + 7 < totalSize { return nil, %sErrSizeOverflow }\n", prefix)
				buf.WriteString("\t\ttotalSize = (totalSize + 7) &^ 7\n")
				fmt.Fprintf(&buf, "\t\tif totalSize + %sSize < totalSize { return nil, %sErrSizeOverflow }\n", f.Name, prefix)
				fmt.Fprintf(&buf, "\ttotalSize += %sSize\n", f.Name)
				buf.WriteString("\t}\n")
			case TypeSliceString:
				fmt.Fprintf(&buf, "\t%sLen := len(u.%s)\n", f.Name, f.Name)
				fmt.Fprintf(&buf, "\tif %sLen > 0 {\n", f.Name)
				buf.WriteString("\t\t// Slice array of string headers (size of Go string header)\n")
				fmt.Fprintf(&buf, "\t\t%sHeaderSize := %sLen * int(unsafe.Sizeof(\"\"))\n", f.Name, f.Name)
				fmt.Fprintf(&buf, "\t\tif %sHeaderSize / %sLen != int(unsafe.Sizeof(\"\")) { return nil, %sErrSizeOverflow }\n", f.Name, f.Name, prefix)
				fmt.Fprintf(&buf, "\t\tif totalSize + 7 < totalSize { return nil, %sErrSizeOverflow }\n", prefix)
				buf.WriteString("\t\ttotalSize = (totalSize + 7) &^ 7\n")
				fmt.Fprintf(&buf, "\t\tif totalSize + %sHeaderSize < totalSize { return nil, %sErrSizeOverflow }\n", f.Name, prefix)
				fmt.Fprintf(&buf, "\ttotalSize += %sHeaderSize\n", f.Name)
				buf.WriteString("\t\t// Add string backing bytes\n")
				fmt.Fprintf(&buf, "\t\tfor i := 0; i < %sLen; i++ {\n", f.Name)
				fmt.Fprintf(&buf, "\t\t\tstrLen := len(u.%s[i])\n", f.Name)
				fmt.Fprintf(&buf, "\t\t\tif totalSize + strLen < totalSize { return nil, %sErrSizeOverflow }\n", prefix)
				fmt.Fprintf(&buf, "\t\t\ttotalSize += strLen\n")
				buf.WriteString("\t\t}\n")
				buf.WriteString("\t}\n")
			case TypeAny:
				fmt.Fprintf(&buf, "\t%sBytes, %sType, err := %sMarshalAny(u.%s)\n", f.Name, f.Name, prefix, f.Name)
				buf.WriteString("\tif err != nil { return nil, err }\n")
				fmt.Fprintf(&buf, "\t%sLen := len(%sBytes)\n", f.Name, f.Name)
				fmt.Fprintf(&buf, "\tif uint64(%sLen) > 0xFFFFFFFF {\n", f.Name)
				fmt.Fprintf(&buf, "\t\treturn nil, %sErrSizeOverflow\n", prefix)
				buf.WriteString("\t}\n")
				fmt.Fprintf(&buf, "\tif %sLen > 0 {\n", f.Name)
				fmt.Fprintf(&buf, "\t\tif totalSize + 7 < totalSize { return nil, %sErrSizeOverflow }\n", prefix)
				buf.WriteString("\t\ttotalSize = (totalSize + 7) &^ 7\n")
				fmt.Fprintf(&buf, "\t\tif totalSize + %sLen < totalSize { return nil, %sErrSizeOverflow }\n", f.Name, prefix)
				fmt.Fprintf(&buf, "\ttotalSize += %sLen\n", f.Name)
				buf.WriteString("\t}\n")
			case TypeStructPtr:
				fmt.Fprintf(&buf, "\tvar %sBytes []byte\n", f.Name)
				fmt.Fprintf(&buf, "\tif u.%s != nil {\n", f.Name)
				buf.WriteString("\t\tvar err error\n")
				fmt.Fprintf(&buf, "\t\t%sBytes, err = marshal%sWithDepth(u.%s, nil, depth+1)\n", f.Name, f.BaseType, f.Name)
				buf.WriteString("\t\tif err != nil { return nil, err }\n")
				buf.WriteString("\t}\n")
				fmt.Fprintf(&buf, "\t%sLen := len(%sBytes)\n", f.Name, f.Name)
				fmt.Fprintf(&buf, "\tif %sLen > 0 {\n", f.Name)
				fmt.Fprintf(&buf, "\t\tif totalSize + 7 < totalSize { return nil, %sErrSizeOverflow }\n", prefix)
				buf.WriteString("\t\ttotalSize = (totalSize + 7) &^ 7\n")
				fmt.Fprintf(&buf, "\t\tif totalSize + %sLen < totalSize { return nil, %sErrSizeOverflow }\n", f.Name, prefix)
				fmt.Fprintf(&buf, "\ttotalSize += %sLen\n", f.Name)
				buf.WriteString("\t}\n")
			}
		}
		fmt.Fprintf(&buf, "\tif totalSize + 7 < totalSize { return nil, %sErrSizeOverflow }\n", prefix)
		buf.WriteString("\ttotalSize = (totalSize + 7) &^ 7\n")

		buf.WriteString("\n\t// Ensure output buffer is aligned and large enough\n")
		buf.WriteString("\tif cap(buf) < totalSize || uintptr(unsafe.Pointer(unsafe.SliceData(buf)))%8 != 0 {\n")
		fmt.Fprintf(&buf, "\t\tbuf = %sAlignedBuffer(totalSize)\n", prefix)
		buf.WriteString("\t}\n")
		buf.WriteString("\tbuf = buf[:totalSize]\n\n")

		buf.WriteString("\t// Write 8-byte format signature: 'LTZ0' + FormatVersion + layout fingerprint\n")
		buf.WriteString("\t*(*[4]byte)(unsafe.Pointer(&buf[0])) = [4]byte{'L', 'T', 'Z', '0'}\n")
		fmt.Fprintf(&buf, "\tbuf[4] = %sFormatVersion\n", prefix)
		fmt.Fprintf(&buf, "\tbuf[5] = %d\n", fp&0xFF)
		fmt.Fprintf(&buf, "\tbuf[6] = %d\n", (fp>>8)&0xFF)
		fmt.Fprintf(&buf, "\tbuf[7] = %d\n\n", (fp>>16)&0xFF)

		buf.WriteString("\t// Write directly to the buffer's mirror pointer (O1 Optimization: No stack allocation/double-copy!)\n")
		buf.WriteString("\t// Zero the fixed size header to prevent padding data leaks\n")
		fmt.Fprintf(&buf, "\t*(*%s)(unsafe.Pointer(&buf[8])) = %s{}\n", mirrorName, mirrorName)
		fmt.Fprintf(&buf, "\tmirror := (*%s)(unsafe.Pointer(&buf[8]))\n\n", mirrorName)

		// Primitive assignments directly to the buffer
		for _, f := range s.Fields {
			if f.Kind == TypePrimitive {
				fmt.Fprintf(&buf, "\tmirror.%s = u.%s\n", f.Name, f.Name)
			}
		}

		// Write offsets and copy variable payloads
		hasVariableFields := false
		for _, f := range s.Fields {
			if f.Kind != TypePrimitive {
				hasVariableFields = true
				break
			}
		}
		if hasVariableFields {
			buf.WriteString("\tcurrentOffset := uintptr((8 + fixedSize + 7) &^ 7)\n")
			buf.WriteString("\tif currentOffset > uintptr(8 + fixedSize) {\n")
			buf.WriteString("\t\tclear(buf[8+fixedSize:currentOffset])\n")
			buf.WriteString("\t}\n\n")
		}

		for _, f := range s.Fields {
			switch f.Kind {
			case TypeString:
				fmt.Fprintf(&buf, "\tif %sLen > 0 {\n", f.Name)
				buf.WriteString("\t\tpadOffset := (currentOffset + 7) &^ 7\n")
				buf.WriteString("\t\tif padOffset > currentOffset {\n")
				buf.WriteString("\t\t\tclear(buf[currentOffset:padOffset])\n")
				buf.WriteString("\t\t}\n")
				buf.WriteString("\t\tcurrentOffset = padOffset\n")
				fmt.Fprintf(&buf, "\t\tmirror.%s.offset = currentOffset\n", f.Name)
				fmt.Fprintf(&buf, "\t\tmirror.%s.length = %sLen\n", f.Name, f.Name)
				fmt.Fprintf(&buf, "\t\tcopy(buf[currentOffset:], u.%s)\n", f.Name)
				fmt.Fprintf(&buf, "\t\tcurrentOffset += uintptr(%sLen)\n", f.Name)
				buf.WriteString("\t} else {\n")
				fmt.Fprintf(&buf, "\t\tmirror.%s.offset = 0\n", f.Name)
				fmt.Fprintf(&buf, "\t\tmirror.%s.length = 0\n", f.Name)
				buf.WriteString("\t}\n\n")
			case TypeBytes:
				fmt.Fprintf(&buf, "\tif %sLen > 0 {\n", f.Name)
				buf.WriteString("\t\tpadOffset := (currentOffset + 7) &^ 7\n")
				buf.WriteString("\t\tif padOffset > currentOffset {\n")
				buf.WriteString("\t\t\tclear(buf[currentOffset:padOffset])\n")
				buf.WriteString("\t\t}\n")
				buf.WriteString("\t\tcurrentOffset = padOffset\n")
				fmt.Fprintf(&buf, "\t\tmirror.%s.offset = currentOffset\n", f.Name)
				fmt.Fprintf(&buf, "\t\tmirror.%s.length = %sLen\n", f.Name, f.Name)
				fmt.Fprintf(&buf, "\t\tcopy(buf[currentOffset:], u.%s)\n", f.Name)
				fmt.Fprintf(&buf, "\t\tcurrentOffset += uintptr(%sLen)\n", f.Name)
				buf.WriteString("\t} else {\n")
				fmt.Fprintf(&buf, "\t\tif u.%s != nil {\n\t\t\tmirror.%s.offset = currentOffset\n\t\t} else {\n\t\t\tmirror.%s.offset = 0\n\t\t}\n", f.Name, f.Name, f.Name)
				fmt.Fprintf(&buf, "\t\tmirror.%s.length = 0\n", f.Name)
				buf.WriteString("\t}\n\n")
			case TypeSlicePrimitive:
				fmt.Fprintf(&buf, "\tif %sLen > 0 {\n", f.Name)
				buf.WriteString("\t\tpadOffset := (currentOffset + 7) &^ 7\n")
				buf.WriteString("\t\tif padOffset > currentOffset {\n")
				buf.WriteString("\t\t\tclear(buf[currentOffset:padOffset])\n")
				buf.WriteString("\t\t}\n")
				buf.WriteString("\t\tcurrentOffset = padOffset\n")
				fmt.Fprintf(&buf, "\t\tmirror.%s.offset = currentOffset\n", f.Name)
				fmt.Fprintf(&buf, "\t\tmirror.%s.length = %sLen\n", f.Name, f.Name)
				fmt.Fprintf(&buf, "\t\tvarSize := %sLen * int(unsafe.Sizeof(%sDummy))\n", f.Name, f.Name)
				fmt.Fprintf(&buf, "\t\tsliceBytes := unsafe.Slice((*byte)(unsafe.Pointer(&u.%s[0])), varSize)\n", f.Name)
				buf.WriteString("\t\tcopy(buf[currentOffset:], sliceBytes)\n")
				fmt.Fprintf(&buf, "\t\tcurrentOffset += uintptr(varSize)\n")
				buf.WriteString("\t} else {\n")
				fmt.Fprintf(&buf, "\t\tif u.%s != nil {\n\t\t\tmirror.%s.offset = currentOffset\n\t\t} else {\n\t\t\tmirror.%s.offset = 0\n\t\t}\n", f.Name, f.Name, f.Name)
				fmt.Fprintf(&buf, "\t\tmirror.%s.length = 0\n", f.Name)
				buf.WriteString("\t}\n\n")
			case TypeSliceString:
				fmt.Fprintf(&buf, "\tif %sLen > 0 {\n", f.Name)
				buf.WriteString("\t\tpadOffset := (currentOffset + 7) &^ 7\n")
				buf.WriteString("\t\tif padOffset > currentOffset {\n")
				buf.WriteString("\t\t\tclear(buf[currentOffset:padOffset])\n")
				buf.WriteString("\t\t}\n")
				buf.WriteString("\t\tcurrentOffset = padOffset\n")
				fmt.Fprintf(&buf, "\t\tmirror.%s.offset = currentOffset\n", f.Name)
				fmt.Fprintf(&buf, "\t\tmirror.%s.length = %sLen\n", f.Name, f.Name)
				buf.WriteString("\t\t// First reserve space for slice of string headers (16B each)\n")
				buf.WriteString("\t\tstrArrayOffset := currentOffset\n")
				fmt.Fprintf(&buf, "\t\tcurrentOffset += uintptr(%sLen * 16)\n", f.Name)
				buf.WriteString("\t\t// Write string bytes and fill array headers\n")
				fmt.Fprintf(&buf, "\t\tfor i := 0; i < %sLen; i++ {\n", f.Name)
				fmt.Fprintf(&buf, "\t\t\tstrLen := len(u.%s[i])\n", f.Name)
				fmt.Fprintf(&buf, "\t\t\tcopy(buf[currentOffset:], u.%s[i])\n", f.Name)
				buf.WriteString("\t\t\t// Fill header in slice array\n")
				buf.WriteString("\t\t\tentryPtr := strArrayOffset + uintptr(i*16)\n")
				buf.WriteString("\t\t\t*(*uintptr)(unsafe.Pointer(&buf[entryPtr])) = currentOffset\n")
				buf.WriteString("\t\t\t*(*int)(unsafe.Pointer(&buf[entryPtr+8])) = strLen\n")
				buf.WriteString("\t\t\tcurrentOffset += uintptr(strLen)\n")
				buf.WriteString("\t\t}\n")
				buf.WriteString("\t} else {\n")
				fmt.Fprintf(&buf, "\t\tif u.%s != nil {\n\t\t\tmirror.%s.offset = currentOffset\n\t\t} else {\n\t\t\tmirror.%s.offset = 0\n\t\t}\n", f.Name, f.Name, f.Name)
				fmt.Fprintf(&buf, "\t\tmirror.%s.length = 0\n", f.Name)
				buf.WriteString("\t}\n\n")
			case TypeAny:
				fmt.Fprintf(&buf, "\tif %sType != %sTypeNull {\n", f.Name, prefix)
				fmt.Fprintf(&buf, "\t\tif %sLen > 0 {\n", f.Name)
				buf.WriteString("\t\t\tpadOffset := (currentOffset + 7) &^ 7\n")
				buf.WriteString("\t\t\tif padOffset > currentOffset {\n")
				buf.WriteString("\t\t\t\tclear(buf[currentOffset:padOffset])\n")
				buf.WriteString("\t\t\t}\n")
				buf.WriteString("\t\t\tcurrentOffset = padOffset\n")
				fmt.Fprintf(&buf, "\t\t\tmirror.%s.offset = currentOffset\n", f.Name)
				fmt.Fprintf(&buf, "\t\t\tmirror.%s.length = uint32(%sLen)\n", f.Name, f.Name)
				fmt.Fprintf(&buf, "\t\t\tmirror.%s.valType = uint32(%sType)\n", f.Name, f.Name)
				fmt.Fprintf(&buf, "\t\t\tcopy(buf[currentOffset:], %sBytes)\n", f.Name)
				fmt.Fprintf(&buf, "\t\t\tcurrentOffset += uintptr(%sLen)\n", f.Name)
				buf.WriteString("\t\t} else {\n")
				fmt.Fprintf(&buf, "\t\t\tmirror.%s.offset = 0\n", f.Name)
				fmt.Fprintf(&buf, "\t\t\tmirror.%s.length = 0\n", f.Name)
				fmt.Fprintf(&buf, "\t\t\tmirror.%s.valType = uint32(%sType)\n", f.Name, f.Name)
				buf.WriteString("\t\t}\n")
				buf.WriteString("\t} else {\n")
				fmt.Fprintf(&buf, "\t\tmirror.%s.offset = 0\n", f.Name)
				fmt.Fprintf(&buf, "\t\tmirror.%s.length = 0\n", f.Name)
				fmt.Fprintf(&buf, "\t\tmirror.%s.valType = 0\n", f.Name)
				buf.WriteString("\t}\n\n")
			case TypeStructPtr:
				fmt.Fprintf(&buf, "\tif %sLen > 0 {\n", f.Name)
				buf.WriteString("\t\tpadOffset := (currentOffset + 7) &^ 7\n")
				buf.WriteString("\t\tif padOffset > currentOffset {\n")
				buf.WriteString("\t\t\tclear(buf[currentOffset:padOffset])\n")
				buf.WriteString("\t\t}\n")
				buf.WriteString("\t\tcurrentOffset = padOffset\n")
				fmt.Fprintf(&buf, "\t\tmirror.%s = currentOffset\n", f.Name)
				fmt.Fprintf(&buf, "\t\tcopy(buf[currentOffset:], %sBytes)\n", f.Name)
				fmt.Fprintf(&buf, "\t\tcurrentOffset += uintptr(%sLen)\n", f.Name)
				buf.WriteString("\t} else {\n")
				fmt.Fprintf(&buf, "\t\tmirror.%s = 0\n", f.Name)
				buf.WriteString("\t}\n\n")
			}
		}

		if hasVariableFields {
			buf.WriteString("\tif currentOffset < uintptr(totalSize) {\n")
			buf.WriteString("\t\tclear(buf[currentOffset:totalSize])\n")
			buf.WriteString("\t}\n")
		} else {
			buf.WriteString("\tif 8 + fixedSize < totalSize {\n")
			buf.WriteString("\t\tclear(buf[8+fixedSize:totalSize])\n")
			buf.WriteString("\t}\n")
		}

		buf.WriteString("\treturn buf, nil\n")
		buf.WriteString("}\n\n")

		// 3. Generate Unmarshal Method (strict by default; lenient variant below)
		fmt.Fprintf(&buf, "// Unmarshal%s deserializes the buffer using SBC-IPR in strict mode.\n", s.Name)
		buf.WriteString("// It requires the full schema to be present and rejects truncated payloads.\n")
		buf.WriteString("// WARNING: Unmarshaled strings and slices point directly into buf.\n")
		buf.WriteString("// The input buf MUST outlive the returned structure u to prevent use-after-free corruption.\n")
		fmt.Fprintf(&buf, "func Unmarshal%s(buf []byte, u *%s) error {\n", s.Name, s.Name)
		fmt.Fprintf(&buf, "\tif u == nil {\n\t\treturn %sErrNilDestination\n\t}\n", prefix)
		fmt.Fprintf(&buf, "\treturn unmarshal%sStrictWithDepth(buf, u, 0)\n", s.Name)
		buf.WriteString("}\n\n")

		fmt.Fprintf(&buf, "// Unmarshal%sLenient deserializes the buffer using SBC-IPR in lenient mode.\n", s.Name)
		buf.WriteString("// Fields missing from a shorter payload (e.g. written by an older schema) are left at their zero values.\n")
		buf.WriteString("// WARNING: Unmarshaled strings and slices point directly into buf.\n")
		buf.WriteString("// The input buf MUST outlive the returned structure u to prevent use-after-free corruption.\n")
		fmt.Fprintf(&buf, "func Unmarshal%sLenient(buf []byte, u *%s) error {\n", s.Name, s.Name)
		fmt.Fprintf(&buf, "\tif u == nil {\n\t\treturn %sErrNilDestination\n\t}\n", prefix)
		fmt.Fprintf(&buf, "\treturn unmarshal%sLenientWithDepth(buf, u, 0)\n", s.Name)
		buf.WriteString("}\n\n")

		fmt.Fprintf(&buf, "func unmarshal%sLenientWithDepth(buf []byte, u *%s, depth int) error {\n", s.Name, s.Name)
		fmt.Fprintf(&buf, "\tif u == nil {\n\t\treturn %sErrNilDestination\n\t}\n", prefix)
		fmt.Fprintf(&buf, "\tif depth > %sDefaultMaxDepth {\n", prefix)
		fmt.Fprintf(&buf, "\t\treturn %sErrMaxDepthExceeded\n", prefix)
		buf.WriteString("\t}\n")
		fmt.Fprintf(&buf, "\tif len(buf) < 8 {\n")
		fmt.Fprintf(&buf, "\t\treturn %sErrBufferTooShort\n", prefix)
		buf.WriteString("\t}\n")
		buf.WriteString("\tif uintptr(unsafe.Pointer(&buf[0]))%8 != 0 {\n")
		fmt.Fprintf(&buf, "\t\treturn %sErrUnalignedBuffer\n", prefix)
		buf.WriteString("\t}\n")
		fmt.Fprintf(&buf, "\tif *(*[4]byte)(unsafe.Pointer(&buf[0])) != [4]byte{'L', 'T', 'Z', '0'} || (buf[4] != 1 && buf[4] != %sFormatVersion) {\n", prefix)
		fmt.Fprintf(&buf, "\t\treturn %sErrInvalidHeader\n", prefix)
		buf.WriteString("\t}\n")
		for _, f := range s.Fields {
			if f.Kind == TypeStructPtr {
				fmt.Fprintf(&buf, "\tprev_%s := u.%s\n", f.Name, f.Name)
			}
		}
		fmt.Fprintf(&buf, "\t*u = %s{}\n", s.Name)
		buf.WriteString("\tif len(buf) == 8 {\n")
		buf.WriteString("\t\treturn nil\n")
		buf.WriteString("\t}\n")
		fmt.Fprintf(&buf, "\tvar mirror *%s\n", mirrorName)
		fmt.Fprintf(&buf, "\tif len(buf) >= 8+int(unsafe.Sizeof(%s{})) {\n", mirrorName)
		fmt.Fprintf(&buf, "\t\tmirror = (*%s)(unsafe.Pointer(&buf[8]))\n", mirrorName)
		buf.WriteString("\t} else {\n")
		fmt.Fprintf(&buf, "\t\tvar mirrorStorage %s\n", mirrorName)
		fmt.Fprintf(&buf, "\t\tcopy(unsafe.Slice((*byte)(unsafe.Pointer(&mirrorStorage)), unsafe.Sizeof(%s{})), buf[8:])\n", mirrorName)
		buf.WriteString("\t\tmirror = &mirrorStorage\n")
		buf.WriteString("\t}\n\n")

		// Bounds checking utilizing sentinel errors (guarded by offset bounds checking for schema evolution)
		for _, f := range s.Fields {
			fmt.Fprintf(&buf, "\tif 8 + unsafe.Offsetof(mirror.%s) + unsafe.Sizeof(mirror.%s) <= uintptr(len(buf)) {\n", f.Name, f.Name)
			switch f.Kind {
			case TypeString:
				fmt.Fprintf(&buf, "\t\tif mirror.%s.offset > uintptr(len(buf)) || mirror.%s.length < 0 || mirror.%s.length > len(buf)-int(mirror.%s.offset) {\n", f.Name, f.Name, f.Name, f.Name)
				fmt.Fprintf(&buf, "\t\t\treturn %sErrStringOutOfBounds\n", prefix)
				buf.WriteString("\t\t}\n")
			case TypeAny:
				fmt.Fprintf(&buf, "\t\tif mirror.%s.offset > uintptr(len(buf)) || mirror.%s.length < 0 {\n", f.Name, f.Name)
				fmt.Fprintf(&buf, "\t\t\treturn %sErrStringOutOfBounds\n", prefix)
				buf.WriteString("\t\t}\n")
				fmt.Fprintf(&buf, "\t\tif mirror.%s.length > 0 && mirror.%s.offset %% 8 != 0 {\n", f.Name, f.Name)
				fmt.Fprintf(&buf, "\t\t\treturn %sErrUnalignedBuffer\n", prefix)
				buf.WriteString("\t\t}\n")
				fmt.Fprintf(&buf, "\t\tif int(mirror.%s.length) > len(buf)-int(mirror.%s.offset) {\n", f.Name, f.Name)
				fmt.Fprintf(&buf, "\t\t\treturn %sErrStringOutOfBounds\n", prefix)
				buf.WriteString("\t\t}\n")
			case TypeBytes:
				fmt.Fprintf(&buf, "\t\tif mirror.%s.offset > uintptr(len(buf)) || mirror.%s.length < 0 || mirror.%s.length > len(buf)-int(mirror.%s.offset) {\n", f.Name, f.Name, f.Name, f.Name)
				fmt.Fprintf(&buf, "\t\t\treturn %sErrSliceOutOfBounds\n", prefix)
				buf.WriteString("\t\t}\n")
			case TypeSlicePrimitive:
				fmt.Fprintf(&buf, "\t\tvar %sDummy %s\n", f.Name, f.BaseType)
				fmt.Fprintf(&buf, "\t\tif mirror.%s.offset > uintptr(len(buf)) || mirror.%s.length < 0 {\n", f.Name, f.Name)
				fmt.Fprintf(&buf, "\t\t\treturn %sErrSliceOutOfBounds\n", prefix)
				buf.WriteString("\t\t}\n")
				fmt.Fprintf(&buf, "\t\tif mirror.%s.length > 0 && mirror.%s.offset %% uintptr(unsafe.Alignof(%sDummy)) != 0 {\n", f.Name, f.Name, f.Name)
				fmt.Fprintf(&buf, "\t\t\treturn %sErrUnalignedBuffer\n", prefix)
				buf.WriteString("\t\t}\n")
				fmt.Fprintf(&buf, "\t\tif mirror.%s.length > (len(buf)-int(mirror.%s.offset))/int(unsafe.Sizeof(%sDummy)) {\n", f.Name, f.Name, f.Name)
				fmt.Fprintf(&buf, "\t\t\treturn %sErrSliceOutOfBounds\n", prefix)
				buf.WriteString("\t\t}\n")
			case TypeSliceString:
				fmt.Fprintf(&buf, "\t\tif mirror.%s.offset > uintptr(len(buf)) || mirror.%s.length < 0 {\n", f.Name, f.Name)
				fmt.Fprintf(&buf, "\t\t\treturn %sErrSliceOutOfBounds\n", prefix)
				buf.WriteString("\t\t}\n")
				fmt.Fprintf(&buf, "\t\tif mirror.%s.length > 0 && mirror.%s.offset %% 8 != 0 {\n", f.Name, f.Name)
				fmt.Fprintf(&buf, "\t\t\treturn %sErrUnalignedBuffer\n", prefix)
				buf.WriteString("\t\t}\n")
				fmt.Fprintf(&buf, "\t\tif mirror.%s.length > (len(buf)-int(mirror.%s.offset))/int(unsafe.Sizeof(\"\")) {\n", f.Name, f.Name)
				fmt.Fprintf(&buf, "\t\t\treturn %sErrSliceOutOfBounds\n", prefix)
				buf.WriteString("\t\t}\n")
			case TypeStructPtr:
				// Secure nested bounds checks: check start offset AND full nested struct size
				fmt.Fprintf(&buf, "\t\tif mirror.%s > uintptr(len(buf)) || (mirror.%s > 0 && mirror.%s < 8+unsafe.Sizeof(%s{})) {\n", f.Name, f.Name, f.Name, mirrorName)
				fmt.Fprintf(&buf, "\t\t\treturn %sErrPointerOutOfBounds\n", prefix)
				buf.WriteString("\t\t}\n")
				fmt.Fprintf(&buf, "\t\tif mirror.%s > 0 && mirror.%s %% 8 != 0 {\n", f.Name, f.Name)
				fmt.Fprintf(&buf, "\t\t\treturn %sErrUnalignedBuffer\n", prefix)
				buf.WriteString("\t\t}\n")
				fmt.Fprintf(&buf, "\t\tif mirror.%s > 0 && uintptr(len(buf))-mirror.%s < 8+unsafe.Sizeof(%s{}) {\n", f.Name, f.Name, getMirrorName(f.BaseType))
				fmt.Fprintf(&buf, "\t\t\treturn %sErrPointerOutOfBounds\n", prefix)
				buf.WriteString("\t\t}\n")
			}
			buf.WriteString("\t}\n")
		}
		buf.WriteString("\n")

		// Assign Primitives individually (guarded by offset bounds checking for schema evolution)
		for _, f := range s.Fields {
			if f.Kind == TypePrimitive {
				fmt.Fprintf(&buf, "\tif 8 + unsafe.Offsetof(mirror.%s) + unsafe.Sizeof(mirror.%s) <= uintptr(len(buf)) {\n", f.Name, f.Name)
				fmt.Fprintf(&buf, "\t\tu.%s = mirror.%s\n", f.Name, f.Name)
				buf.WriteString("\t}\n")
			}
		}

		// Swizzle variable fields using inlined pointer arithmetic and unsafe.Add (O5 & O11 Optimization)
		for _, f := range s.Fields {
			if f.Kind == TypePrimitive {
				continue
			}
			fmt.Fprintf(&buf, "\tif 8 + unsafe.Offsetof(mirror.%s) + unsafe.Sizeof(mirror.%s) <= uintptr(len(buf)) {\n", f.Name, f.Name)
			switch f.Kind {
			case TypeString:
				fmt.Fprintf(&buf, "\t\tif mirror.%s.length > 0 {\n", f.Name)
				fmt.Fprintf(&buf, "\t\t\tu.%s = unsafe.String((*byte)(unsafe.Add(unsafe.Pointer(&buf[0]), mirror.%s.offset)), mirror.%s.length)\n", f.Name, f.Name, f.Name)
				buf.WriteString("\t\t} else {\n")
				fmt.Fprintf(&buf, "\t\t\tu.%s = \"\"\n", f.Name)
				buf.WriteString("\t\t}\n")
			case TypeBytes:
				fmt.Fprintf(&buf, "\t\tif mirror.%s.length > 0 {\n", f.Name)
				fmt.Fprintf(&buf, "\t\t\tu.%s = unsafe.Slice((*byte)(unsafe.Add(unsafe.Pointer(&buf[0]), mirror.%s.offset)), mirror.%s.length)\n", f.Name, f.Name, f.Name)
				fmt.Fprintf(&buf, "\t\t} else if mirror.%s.offset != 0 {\n", f.Name)
				fmt.Fprintf(&buf, "\t\t\tu.%s = []byte{}\n", f.Name)
				buf.WriteString("\t\t} else {\n")
				fmt.Fprintf(&buf, "\t\t\tu.%s = nil\n", f.Name)
				buf.WriteString("\t\t}\n")
			case TypeSlicePrimitive:
				fmt.Fprintf(&buf, "\t\tif mirror.%s.length > 0 {\n", f.Name)
				fmt.Fprintf(&buf, "\t\t\tu.%s = unsafe.Slice((*%s)(unsafe.Add(unsafe.Pointer(&buf[0]), mirror.%s.offset)), mirror.%s.length)\n", f.Name, f.BaseType, f.Name, f.Name)
				fmt.Fprintf(&buf, "\t\t} else if mirror.%s.offset != 0 {\n", f.Name)
				fmt.Fprintf(&buf, "\t\t\tu.%s = []%s{}\n", f.Name, f.BaseType)
				buf.WriteString("\t\t} else {\n")
				fmt.Fprintf(&buf, "\t\t\tu.%s = nil\n", f.Name)
				buf.WriteString("\t\t}\n")
			case TypeSliceString:
				fmt.Fprintf(&buf, "\t\tif mirror.%s.length > 0 {\n", f.Name)
				fmt.Fprintf(&buf, "\t\t\tstrHeaders := unsafe.Slice((*struct{ offset uintptr; length int })(unsafe.Add(unsafe.Pointer(&buf[0]), mirror.%s.offset)), mirror.%s.length)\n", f.Name, f.Name)
				buf.WriteString("\t\t\t// Validate every string header before creating any unsafe.String view.\n")
				buf.WriteString("\t\t\tfor i := 0; i < len(strHeaders); i++ {\n")
				buf.WriteString("\t\t\t\toff := uint64(strHeaders[i].offset)\n")
				buf.WriteString("\t\t\t\tlength := strHeaders[i].length\n")
				buf.WriteString("\t\t\t\tif length < 0 || off > uint64(len(buf)) || uint64(length) > uint64(len(buf))-off {\n")
				fmt.Fprintf(&buf, "\t\t\t\t\treturn %sErrStringOutOfBounds\n", prefix)
				buf.WriteString("\t\t\t\t}\n")
				buf.WriteString("\t\t\t}\n")
				fmt.Fprintf(&buf, "\t\t\tslice := make([]string, len(strHeaders))\n")
				buf.WriteString("\t\t\tfor i := 0; i < len(strHeaders); i++ {\n")
				buf.WriteString("\t\t\t\tif strHeaders[i].length > 0 {\n")
				fmt.Fprintf(&buf, "\t\t\t\t\tslice[i] = unsafe.String((*byte)(unsafe.Add(unsafe.Pointer(&buf[0]), strHeaders[i].offset)), strHeaders[i].length)\n")
				buf.WriteString("\t\t\t\t}\n")
				buf.WriteString("\t\t\t}\n")
				fmt.Fprintf(&buf, "\t\t\tu.%s = slice\n", f.Name)
				fmt.Fprintf(&buf, "\t\t} else if mirror.%s.offset != 0 {\n", f.Name)
				fmt.Fprintf(&buf, "\t\t\tu.%s = []string{}\n", f.Name)
				buf.WriteString("\t\t} else {\n")
				fmt.Fprintf(&buf, "\t\t\tu.%s = nil\n", f.Name)
				buf.WriteString("\t\t}\n")
			case TypeAny:
				fmt.Fprintf(&buf, "\t\tif mirror.%s.valType != 0 {\n", f.Name)
				fmt.Fprintf(&buf, "\t\t\tif mirror.%s.length > 0 {\n", f.Name)
				fmt.Fprintf(&buf, "\t\t\t\tu.%s = %sNewDynamic(buf[mirror.%s.offset : mirror.%s.offset+uintptr(mirror.%s.length)], uint8(mirror.%s.valType))\n", f.Name, prefix, f.Name, f.Name, f.Name, f.Name)
				buf.WriteString("\t\t\t} else {\n")
				fmt.Fprintf(&buf, "\t\t\t\tu.%s = %sNewDynamic([]byte{}, uint8(mirror.%s.valType))\n", f.Name, prefix, f.Name)
				buf.WriteString("\t\t\t}\n")
				buf.WriteString("\t\t} else {\n")
				fmt.Fprintf(&buf, "\t\t\tu.%s = nil\n", f.Name)
				buf.WriteString("\t\t}\n")
			case TypeStructPtr:
				fmt.Fprintf(&buf, "\t\tif mirror.%s > 0 {\n", f.Name)
				fmt.Fprintf(&buf, "\t\t\tu.%s = prev_%s\n", f.Name, f.Name)
				fmt.Fprintf(&buf, "\t\t\tif u.%s == nil {\n", f.Name)
				fmt.Fprintf(&buf, "\t\t\t\tu.%s = new(%s)\n", f.Name, f.BaseType)
				buf.WriteString("\t\t\t}\n")
				fmt.Fprintf(&buf, "\t\t\terr := unmarshal%sLenientWithDepth(buf[mirror.%s:], u.%s, depth+1)\n", f.BaseType, f.Name, f.Name)
				buf.WriteString("\t\t\tif err != nil { return err }\n")
				buf.WriteString("\t\t} else {\n")
				fmt.Fprintf(&buf, "\t\t\tu.%s = nil\n", f.Name)
				buf.WriteString("\t\t}\n")
			}
			buf.WriteString("\t}\n")
		}

		// Generate Clone method for deep-copying (addresses issue #5: CloneAny deep copy escape hatch)
		fmt.Fprintf(&buf, "\n\treturn nil\n}\n\n")

		// 4. Generate UnmarshalStrict Method
		fmt.Fprintf(&buf, "// Unmarshal%sStrict deserializes the buffer using SBC-IPR in strict mode.\n", s.Name)
		buf.WriteString("// It requires the full schema to be present and rejects truncated payloads.\n")
		buf.WriteString("// The input buf MUST outlive the returned structure u to prevent use-after-free corruption.\n")
		fmt.Fprintf(&buf, "func Unmarshal%sStrict(buf []byte, u *%s) error {\n", s.Name, s.Name)
		fmt.Fprintf(&buf, "\tif u == nil {\n\t\treturn %sErrNilDestination\n\t}\n", prefix)
		fmt.Fprintf(&buf, "\treturn unmarshal%sStrictWithDepth(buf, u, 0)\n", s.Name)
		buf.WriteString("}\n\n")

		fmt.Fprintf(&buf, "func unmarshal%sStrictWithDepth(buf []byte, u *%s, depth int) error {\n", s.Name, s.Name)
		fmt.Fprintf(&buf, "\tif u == nil {\n\t\treturn %sErrNilDestination\n\t}\n", prefix)
		fmt.Fprintf(&buf, "\tif depth > %sDefaultMaxDepth {\n", prefix)
		fmt.Fprintf(&buf, "\t\treturn %sErrMaxDepthExceeded\n", prefix)
		buf.WriteString("\t}\n")
		fmt.Fprintf(&buf, "\tfixedSize := int(unsafe.Sizeof(%s{}))\n", mirrorName)
		fmt.Fprintf(&buf, "\tif len(buf) < 8+fixedSize || len(buf) %% 8 != 0 {\n")
		fmt.Fprintf(&buf, "\t\treturn %sErrBufferTooShort\n", prefix)
		buf.WriteString("\t}\n")
		buf.WriteString("\tif uintptr(unsafe.Pointer(&buf[0]))%8 != 0 {\n")
		fmt.Fprintf(&buf, "\t\treturn %sErrUnalignedBuffer\n", prefix)
		buf.WriteString("\t}\n")
		fmt.Fprintf(&buf, "\tif *(*[4]byte)(unsafe.Pointer(&buf[0])) != [4]byte{'L', 'T', 'Z', '0'} || buf[4] != %sFormatVersion || buf[5] != %d || buf[6] != %d || buf[7] != %d {\n", prefix, fp&0xFF, (fp>>8)&0xFF, (fp>>16)&0xFF)
		fmt.Fprintf(&buf, "\t\treturn %sErrInvalidHeader\n", prefix)
		buf.WriteString("\t}\n")
		for _, f := range s.Fields {
			if f.Kind == TypeStructPtr {
				fmt.Fprintf(&buf, "\tprev_%s := u.%s\n", f.Name, f.Name)
			}
		}
		fmt.Fprintf(&buf, "\t*u = %s{}\n", s.Name)
		fmt.Fprintf(&buf, "\tmirror := (*%s)(unsafe.Pointer(&buf[8]))\n\n", mirrorName)

		// Bounds checking for variable fields in strict mode
		for _, f := range s.Fields {
			switch f.Kind {
			case TypeString:
				fmt.Fprintf(&buf, "\tif mirror.%s.offset > uintptr(len(buf)) || mirror.%s.length < 0 || mirror.%s.length > len(buf)-int(mirror.%s.offset) {\n", f.Name, f.Name, f.Name, f.Name)
				fmt.Fprintf(&buf, "\t\treturn %sErrStringOutOfBounds\n", prefix)
				buf.WriteString("\t}\n")
			case TypeAny:
				fmt.Fprintf(&buf, "\tif mirror.%s.offset > uintptr(len(buf)) || mirror.%s.length < 0 {\n", f.Name, f.Name)
				fmt.Fprintf(&buf, "\t\treturn %sErrStringOutOfBounds\n", prefix)
				buf.WriteString("\t}\n")
				fmt.Fprintf(&buf, "\tif mirror.%s.length > 0 && mirror.%s.offset %% 8 != 0 {\n", f.Name, f.Name)
				fmt.Fprintf(&buf, "\t\treturn %sErrUnalignedBuffer\n", prefix)
				buf.WriteString("\t}\n")
				fmt.Fprintf(&buf, "\tif int(mirror.%s.length) > len(buf)-int(mirror.%s.offset) {\n", f.Name, f.Name)
				fmt.Fprintf(&buf, "\t\treturn %sErrStringOutOfBounds\n", prefix)
				buf.WriteString("\t}\n")
			case TypeBytes:
				fmt.Fprintf(&buf, "\tif mirror.%s.offset > uintptr(len(buf)) || mirror.%s.length < 0 || mirror.%s.length > len(buf)-int(mirror.%s.offset) {\n", f.Name, f.Name, f.Name, f.Name)
				fmt.Fprintf(&buf, "\t\treturn %sErrSliceOutOfBounds\n", prefix)
				buf.WriteString("\t}\n")
			case TypeSlicePrimitive:
				fmt.Fprintf(&buf, "\tvar %sDummy %s\n", f.Name, f.BaseType)
				fmt.Fprintf(&buf, "\tif mirror.%s.offset > uintptr(len(buf)) || mirror.%s.length < 0 {\n", f.Name, f.Name)
				fmt.Fprintf(&buf, "\t\treturn %sErrSliceOutOfBounds\n", prefix)
				buf.WriteString("\t}\n")
				fmt.Fprintf(&buf, "\tif mirror.%s.length > 0 && mirror.%s.offset %% uintptr(unsafe.Alignof(%sDummy)) != 0 {\n", f.Name, f.Name, f.Name)
				fmt.Fprintf(&buf, "\t\treturn %sErrUnalignedBuffer\n", prefix)
				buf.WriteString("\t}\n")
				fmt.Fprintf(&buf, "\tif mirror.%s.length > (len(buf)-int(mirror.%s.offset))/int(unsafe.Sizeof(%sDummy)) {\n", f.Name, f.Name, f.Name)
				fmt.Fprintf(&buf, "\t\treturn %sErrSliceOutOfBounds\n", prefix)
				buf.WriteString("\t}\n")
			case TypeSliceString:
				fmt.Fprintf(&buf, "\tif mirror.%s.offset > uintptr(len(buf)) || mirror.%s.length < 0 {\n", f.Name, f.Name)
				fmt.Fprintf(&buf, "\t\treturn %sErrSliceOutOfBounds\n", prefix)
				buf.WriteString("\t}\n")
				fmt.Fprintf(&buf, "\tif mirror.%s.length > 0 && mirror.%s.offset %% 8 != 0 {\n", f.Name, f.Name)
				fmt.Fprintf(&buf, "\t\treturn %sErrUnalignedBuffer\n", prefix)
				buf.WriteString("\t}\n")
				fmt.Fprintf(&buf, "\tif mirror.%s.length > (len(buf)-int(mirror.%s.offset))/int(unsafe.Sizeof(\"\")) {\n", f.Name, f.Name)
				fmt.Fprintf(&buf, "\t\treturn %sErrSliceOutOfBounds\n", prefix)
				buf.WriteString("\t}\n")
			case TypeStructPtr:
				fmt.Fprintf(&buf, "\tif mirror.%s > uintptr(len(buf)) || (mirror.%s > 0 && mirror.%s < 8+unsafe.Sizeof(%s{})) {\n", f.Name, f.Name, f.Name, mirrorName)
				fmt.Fprintf(&buf, "\t\treturn %sErrPointerOutOfBounds\n", prefix)
				buf.WriteString("\t}\n")
				fmt.Fprintf(&buf, "\tif mirror.%s > 0 && mirror.%s %% 8 != 0 {\n", f.Name, f.Name)
				fmt.Fprintf(&buf, "\t\treturn %sErrUnalignedBuffer\n", prefix)
				buf.WriteString("\t}\n")
				fmt.Fprintf(&buf, "\tif mirror.%s > 0 && uintptr(len(buf))-mirror.%s < 8+unsafe.Sizeof(%s{}) {\n", f.Name, f.Name, getMirrorName(f.BaseType))
				fmt.Fprintf(&buf, "\t\treturn %sErrPointerOutOfBounds\n", prefix)
				buf.WriteString("\t}\n")
			}
		}
		buf.WriteString("\n")

		// Assign Primitives directly in strict mode
		for _, f := range s.Fields {
			if f.Kind == TypePrimitive {
				fmt.Fprintf(&buf, "\tu.%s = mirror.%s\n", f.Name, f.Name)
			}
		}

		// Swizzle variable fields in strict mode
		for _, f := range s.Fields {
			switch f.Kind {
			case TypePrimitive:
				continue
			case TypeString:
				fmt.Fprintf(&buf, "\tif mirror.%s.length > 0 {\n", f.Name)
				fmt.Fprintf(&buf, "\t\tu.%s = unsafe.String((*byte)(unsafe.Add(unsafe.Pointer(&buf[0]), mirror.%s.offset)), mirror.%s.length)\n", f.Name, f.Name, f.Name)
				buf.WriteString("\t} else {\n")
				fmt.Fprintf(&buf, "\t\tu.%s = \"\"\n", f.Name)
				buf.WriteString("\t}\n")
			case TypeBytes:
				fmt.Fprintf(&buf, "\tif mirror.%s.length > 0 {\n", f.Name)
				fmt.Fprintf(&buf, "\t\tu.%s = unsafe.Slice((*byte)(unsafe.Add(unsafe.Pointer(&buf[0]), mirror.%s.offset)), mirror.%s.length)\n", f.Name, f.Name, f.Name)
				fmt.Fprintf(&buf, "\t} else if mirror.%s.offset != 0 {\n", f.Name)
				fmt.Fprintf(&buf, "\t\tu.%s = []byte{}\n", f.Name)
				buf.WriteString("\t} else {\n")
				fmt.Fprintf(&buf, "\t\tu.%s = nil\n", f.Name)
				buf.WriteString("\t}\n")
			case TypeSlicePrimitive:
				fmt.Fprintf(&buf, "\tif mirror.%s.length > 0 {\n", f.Name)
				fmt.Fprintf(&buf, "\t\tu.%s = unsafe.Slice((*%s)(unsafe.Add(unsafe.Pointer(&buf[0]), mirror.%s.offset)), mirror.%s.length)\n", f.Name, f.BaseType, f.Name, f.Name)
				fmt.Fprintf(&buf, "\t} else if mirror.%s.offset != 0 {\n", f.Name)
				fmt.Fprintf(&buf, "\t\tu.%s = []%s{}\n", f.Name, f.BaseType)
				buf.WriteString("\t} else {\n")
				fmt.Fprintf(&buf, "\t\tu.%s = nil\n", f.Name)
				buf.WriteString("\t}\n")
			case TypeSliceString:
				fmt.Fprintf(&buf, "\tif mirror.%s.length > 0 {\n", f.Name)
				fmt.Fprintf(&buf, "\t\tstrHeaders := unsafe.Slice((*struct{ offset uintptr; length int })(unsafe.Add(unsafe.Pointer(&buf[0]), mirror.%s.offset)), mirror.%s.length)\n", f.Name, f.Name)
				buf.WriteString("\t\t// Validate every string header before creating any unsafe.String view.\n")
				buf.WriteString("\t\tfor i := 0; i < len(strHeaders); i++ {\n")
				buf.WriteString("\t\t\toff := uint64(strHeaders[i].offset)\n")
				buf.WriteString("\t\t\tlength := strHeaders[i].length\n")
				buf.WriteString("\t\t\tif length < 0 || off > uint64(len(buf)) || uint64(length) > uint64(len(buf))-off {\n")
				fmt.Fprintf(&buf, "\t\t\t\treturn %sErrStringOutOfBounds\n", prefix)
				buf.WriteString("\t\t\t}\n")
				buf.WriteString("\t\t}\n")
				fmt.Fprintf(&buf, "\t\tslice := make([]string, len(strHeaders))\n")
				buf.WriteString("\t\tfor i := 0; i < len(strHeaders); i++ {\n")
				buf.WriteString("\t\t\tif strHeaders[i].length > 0 {\n")
				fmt.Fprintf(&buf, "\t\t\t\tslice[i] = unsafe.String((*byte)(unsafe.Add(unsafe.Pointer(&buf[0]), strHeaders[i].offset)), strHeaders[i].length)\n")
				buf.WriteString("\t\t\t}\n")
				buf.WriteString("\t\t}\n")
				fmt.Fprintf(&buf, "\t\tu.%s = slice\n", f.Name)
				fmt.Fprintf(&buf, "\t} else if mirror.%s.offset != 0 {\n", f.Name)
				fmt.Fprintf(&buf, "\t\tu.%s = []string{}\n", f.Name)
				buf.WriteString("\t} else {\n")
				fmt.Fprintf(&buf, "\t\tu.%s = nil\n", f.Name)
				buf.WriteString("\t}\n")
			case TypeAny:
				fmt.Fprintf(&buf, "\tif mirror.%s.valType != 0 {\n", f.Name)
				fmt.Fprintf(&buf, "\t\tif mirror.%s.length > 0 {\n", f.Name)
				fmt.Fprintf(&buf, "\t\t\tu.%s = %sNewDynamic(buf[mirror.%s.offset : mirror.%s.offset+uintptr(mirror.%s.length)], uint8(mirror.%s.valType))\n", f.Name, prefix, f.Name, f.Name, f.Name, f.Name)
				buf.WriteString("\t\t} else {\n")
				fmt.Fprintf(&buf, "\t\t\tu.%s = %sNewDynamic([]byte{}, uint8(mirror.%s.valType))\n", f.Name, prefix, f.Name)
				buf.WriteString("\t\t}\n")
				buf.WriteString("\t} else {\n")
				fmt.Fprintf(&buf, "\t\tu.%s = nil\n", f.Name)
				buf.WriteString("\t}\n")
			case TypeStructPtr:
				fmt.Fprintf(&buf, "\tif mirror.%s > 0 {\n", f.Name)
				fmt.Fprintf(&buf, "\t\tu.%s = prev_%s\n", f.Name, f.Name)
				fmt.Fprintf(&buf, "\t\tif u.%s == nil {\n", f.Name)
				fmt.Fprintf(&buf, "\t\t\tu.%s = new(%s)\n", f.Name, f.BaseType)
				buf.WriteString("\t\t}\n")
				fmt.Fprintf(&buf, "\t\terr := unmarshal%sStrictWithDepth(buf[mirror.%s:], u.%s, depth+1)\n", f.BaseType, f.Name, f.Name)
				buf.WriteString("\t\tif err != nil { return err }\n")
				buf.WriteString("\t} else {\n")
				fmt.Fprintf(&buf, "\t\tu.%s = nil\n", f.Name)
				buf.WriteString("\t}\n")
			}
		}
		buf.WriteString("\n\treturn nil\n}\n\n")
		fmt.Fprintf(&buf, "// Clone creates a deep-copy of %s, allocating fresh memory for all string and slice fields.\n", s.Name)
		buf.WriteString("// It returns ErrMaxDepthExceeded for cyclic or excessively deep graphs and propagates failures from any-typed fields.\n")
		fmt.Fprintf(&buf, "func (u *%s) Clone() (*%s, error) {\n", s.Name, s.Name)
		buf.WriteString("\treturn u.cloneWithDepth(0)\n")
		buf.WriteString("}\n\n")

		fmt.Fprintf(&buf, "func (u *%s) cloneWithDepth(depth int) (*%s, error) {\n", s.Name, s.Name)
		buf.WriteString("\tif u == nil {\n\t\treturn nil, nil\n\t}\n")
		fmt.Fprintf(&buf, "\tif depth > %sDefaultMaxDepth {\n", prefix)
		fmt.Fprintf(&buf, "\t\treturn nil, %sErrMaxDepthExceeded\n", prefix)
		buf.WriteString("\t}\n")
		fmt.Fprintf(&buf, "\tres := new(%s)\n", s.Name)
		for _, f := range s.Fields {
			switch f.Kind {
			case TypePrimitive:
				fmt.Fprintf(&buf, "\tres.%s = u.%s\n", f.Name, f.Name)
			case TypeString:
				fmt.Fprintf(&buf, "\tres.%s = strings.Clone(u.%s)\n", f.Name, f.Name)
			case TypeBytes:
				fmt.Fprintf(&buf, "\tif u.%s != nil {\n", f.Name)
				fmt.Fprintf(&buf, "\t\tres.%s = make([]byte, len(u.%s))\n", f.Name, f.Name)
				fmt.Fprintf(&buf, "\t\tcopy(res.%s, u.%s)\n", f.Name, f.Name)
				buf.WriteString("\t}\n")
			case TypeSlicePrimitive:
				fmt.Fprintf(&buf, "\tif u.%s != nil {\n", f.Name)
				fmt.Fprintf(&buf, "\t\tres.%s = make([]%s, len(u.%s))\n", f.Name, f.BaseType, f.Name)
				fmt.Fprintf(&buf, "\t\tcopy(res.%s, u.%s)\n", f.Name, f.Name)
				buf.WriteString("\t}\n")
			case TypeSliceString:
				fmt.Fprintf(&buf, "\tif u.%s != nil {\n", f.Name)
				fmt.Fprintf(&buf, "\t\tres.%s = make([]string, len(u.%s))\n", f.Name, f.Name)
				fmt.Fprintf(&buf, "\t\tfor i := 0; i < len(u.%s); i++ {\n", f.Name)
				fmt.Fprintf(&buf, "\t\t\tres.%s[i] = strings.Clone(u.%s[i])\n", f.Name, f.Name)
				buf.WriteString("\t\t}\n")
				buf.WriteString("\t}\n")
			case TypeAny:
				fmt.Fprintf(&buf, "\tcloned%s, err := %sClone(u.%s)\n", f.Name, prefix, f.Name)
				buf.WriteString("\tif err != nil {\n\t\treturn nil, err\n\t}\n")
				fmt.Fprintf(&buf, "\tres.%s = cloned%s\n", f.Name, f.Name)
			case TypeStructPtr:
				fmt.Fprintf(&buf, "\tif u.%s != nil {\n", f.Name)
				fmt.Fprintf(&buf, "\t\tcloned%s, err := u.%s.cloneWithDepth(depth+1)\n", f.Name, f.Name)
				buf.WriteString("\t\tif err != nil {\n\t\t\treturn nil, err\n\t\t}\n")
				fmt.Fprintf(&buf, "\t\tres.%s = cloned%s\n", f.Name, f.Name)
				buf.WriteString("\t}\n")
			}
		}
		buf.WriteString("\treturn res, nil\n}\n\n")
	}

	// Format code using gofmt
	formatted, err := format.Source(buf.Bytes())
	if err != nil {
		return buf.Bytes(), fmt.Errorf("gofmt failed: %w", err)
	}

	return formatted, nil
}

// isGeneratedFile reports whether a file is litz-gen output, identified by
// the standard generated-code marker. Such files are excluded from the
// type environment so previously generated mirrors do not pollute name
// resolution or spuriously collide with freshly generated ones.
func isGeneratedFile(file *ast.File) bool {
	for _, cg := range file.Comments {
		for _, c := range cg.List {
			if strings.Contains(c.Text, "Code generated by litz-gen") {
				return true
			}
		}
	}
	return false
}

func getMirrorName(baseType string) string {
	return mirrorNameFor(baseType)
}

// mirrorNameFor derives the mirror type name for a struct by lower-casing
// its first rune (not byte, so non-ASCII names stay valid identifiers).
func mirrorNameFor(name string) string {
	r, size := utf8.DecodeRuneInString(name)
	return string(unicode.ToLower(r)) + name[size:] + "LitzMirror"
}

// layoutFingerprint returns the 24-bit FNV-1a hash of a struct's wire
// layout tokens (field kind and primitive size, in declaration order).
// Field names are excluded: renames do not change the wire layout, and
// two structs with equal token sequences have identical mirror layouts
// on all supported platforms. Nested struct layouts are fingerprinted
// in their own payload headers.
func layoutFingerprint(s StructInfo) uint32 {
	var toks strings.Builder
	for _, f := range s.Fields {
		switch f.Kind {
		case TypePrimitive:
			fmt.Fprintf(&toks, "P%d;", f.Size)
		case TypeString:
			toks.WriteString("S;")
		case TypeBytes:
			toks.WriteString("B;")
		case TypeSlicePrimitive:
			fmt.Fprintf(&toks, "SP%d;", f.Size)
		case TypeSliceString:
			toks.WriteString("SS;")
		case TypeAny:
			toks.WriteString("A;")
		case TypeStructPtr:
			toks.WriteString("Ptr;")
		}
	}
	var hash uint32 = 2166136261
	str := toks.String()
	for i := 0; i < len(str); i++ {
		hash ^= uint32(str[i])
		hash *= 16777619
	}
	return hash & 0xFFFFFF
}
