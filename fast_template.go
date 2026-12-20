package ksmux

import (
	"fmt"
	"html/template"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"text/template/parse"
	"unsafe"

	"github.com/kamalshkeir/ksmux/jsonencdec"
)

const (
	maxFastInlineDepth = 16
	maxFastVMBufCap    = 64 << 10
)

type htmlCtx uint8

const (
	ctxText htmlCtx = iota
	ctxAttrDouble
	ctxAttrSingle
	ctxAttrUnquoted
	ctxScript
	ctxStyle
	ctxComment
	ctxTagOpen
	ctxUnsafe
)

type opCode uint8

const (
	opStatic opCode = iota
	opEmit
	opSetVar
	opJump
	opJumpIfFalse
	opRangeBegin
	opRangeNext
	opPushDot
	opPopDot
)

type fastInstr struct {
	op     opCode
	escape bool
	target int // jump target PC
	slot   int // local variable slot
	static []byte
	expr   *fastExpr
}

type exprKind uint8

const (
	exprNil exprKind = iota
	exprDot
	exprRoot
	exprVar
	exprField
	exprLit
	exprLen
	exprNot
	exprAnd
	exprOr
	exprEq
	exprNe
	exprLt
	exprGt
	exprLe
	exprGe
	exprIndex
	exprSafe
	exprJSON
	exprContains
	exprStartWith
	exprFinishWith
	exprAdd
	exprPrintf
	exprPrint
)

type fastFieldStep struct {
	name string
	ic   atomic.Pointer[fieldCacheEntry]
}

type fastExpr struct {
	kind   exprKind
	base   *fastExpr       // nil means current dot for exprField
	steps  []fastFieldStep // field/key path for exprField
	slot   int             // variable slot for exprVar
	lit    fastVal         // pre-unpacked literal for exprLit
	litAny any             // original literal value
	args   []*fastExpr
}

type fastTemplate struct {
	code     []fastInstr
	numVars  int
	maxDepth int
}

type fastLoop struct {
	val   fastVal
	idx   int
	count int
	// Fast slice iteration without reflect:
	isSlice bool
	data    unsafe.Pointer
	elemFT  *fastType
	// Cold fallback for maps, arrays, channels, and direct-iface slices:
	rv      reflect.Value
	mapKeys []reflect.Value
	isMap   bool
}

type fastVMState struct {
	buf   []byte
	dots  []fastVal
	vars  []fastVal
	loops []fastLoop
}

var fastVMPool = sync.Pool{
	New: func() any {
		return &fastVMState{
			buf:   make([]byte, 0, 2048),
			dots:  make([]fastVal, 0, 8),
			vars:  make([]fastVal, 0, 8),
			loops: make([]fastLoop, 0, 4),
		}
	},
}

func acquireFastVM(numVars int) *fastVMState {
	vm := fastVMPool.Get().(*fastVMState)
	vm.buf = vm.buf[:0]
	vm.dots = vm.dots[:0]
	if cap(vm.vars) < numVars {
		vm.vars = make([]fastVal, numVars)
	} else {
		vm.vars = vm.vars[:numVars]
	}
	vm.loops = vm.loops[:0]
	return vm
}

func releaseFastVM(vm *fastVMState) {
	if vm == nil {
		return
	}
	clear(vm.dots)
	clear(vm.vars)
	clear(vm.loops)
	vm.dots = vm.dots[:0]
	vm.vars = vm.vars[:0]
	vm.loops = vm.loops[:0]
	if cap(vm.buf) <= maxFastVMBufCap {
		vm.buf = vm.buf[:0]
		fastVMPool.Put(vm)
	}
}

// compileFastTemplate lowers a parsed html/template into flat bytecode with
// inlined define/template blocks. Returns (nil, false) for any unsupported
// construct or sensitive HTML context so the caller falls back cleanly to
// the standard html/template.
func compileFastTemplate(t *template.Template) (*fastTemplate, bool) {
	if t == nil || t.Tree == nil || t.Tree.Root == nil {
		return nil, false
	}

	trees := make(map[string]*parse.Tree, len(t.Templates()))
	for _, sub := range t.Templates() {
		if sub != nil && sub.Tree != nil {
			trees[sub.Name()] = sub.Tree
		}
	}

	c := &fastCompiler{
		trees:    trees,
		varSlots: make(map[string]int),
		inlining: make(map[string]bool),
		ctx:      ctxText,
	}

	if !c.compileList(t.Tree.Root) {
		return nil, false
	}
	c.flushStatic()

	return &fastTemplate{
		code:     c.code,
		numVars:  len(c.varSlots),
		maxDepth: c.maxDepth,
	}, true
}

type scopeFrame struct {
	parent   *scopeFrame
	dotAlias *fastExpr
	// overlay maps virtual field names (from inlined mapKV calls) directly
	// to caller expressions so no map is allocated at render time.
	overlay map[string]*fastExpr
}

type fastCompiler struct {
	trees    map[string]*parse.Tree
	code     []fastInstr
	pending  []byte
	varSlots map[string]int
	inlining map[string]bool
	depth    int
	maxDepth int
	ctx      htmlCtx
	tagBuf   string
	attrBuf  string
	scope    *scopeFrame
}

func (c *fastCompiler) emitStatic(s string) {
	if len(s) == 0 {
		return
	}
	c.pending = append(c.pending, s...)
	c.ctx = advanceHTMLCtx(c.ctx, s, &c.tagBuf, &c.attrBuf)
}

func (c *fastCompiler) flushStatic() {
	if len(c.pending) == 0 {
		return
	}
	chunk := make([]byte, len(c.pending))
	copy(chunk, c.pending)
	c.pending = c.pending[:0]
	c.code = append(c.code, fastInstr{
		op:     opStatic,
		static: chunk,
	})
}

func (c *fastCompiler) emit(instr fastInstr) int {
	c.flushStatic()
	idx := len(c.code)
	c.code = append(c.code, instr)
	return idx
}

func (c *fastCompiler) slotForVar(name string) int {
	if idx, ok := c.varSlots[name]; ok {
		return idx
	}
	idx := len(c.varSlots)
	c.varSlots[name] = idx
	return idx
}

func (c *fastCompiler) canEmitInCurrentCtx(e *fastExpr) bool {
	switch c.ctx {
	case ctxText:
		return true
	case ctxAttrDouble, ctxAttrSingle:
		attr := strings.ToLower(c.attrBuf)
		if isUnsafeAttr(attr) {
			return false
		}
		return true
	default:
		// ctxScript, ctxStyle, ctxAttrUnquoted, ctxComment, ctxTagOpen, ctxUnsafe
		// always fall back to html/template for full contextual escaping.
		return false
	}
}

func isUnsafeAttr(attr string) bool {
	if strings.HasPrefix(attr, "on") {
		return true
	}
	switch attr {
	case "href", "src", "action", "formaction", "data", "poster", "cite", "style", "srcdoc", "srcset":
		return true
	default:
		return false
	}
}

func sameHTMLCtx(c1 htmlCtx, t1, a1 string, c2 htmlCtx, t2, a2 string) bool {
	if c1 != c2 {
		return false
	}
	if c1 == ctxText || c1 == ctxComment || c1 == ctxScript || c1 == ctxStyle {
		return true
	}
	return t1 == t2 && a1 == a2
}

func (c *fastCompiler) compileList(list *parse.ListNode) bool {
	if list == nil {
		return true
	}
	for _, n := range list.Nodes {
		if !c.compileNode(n) {
			return false
		}
	}
	return true
}

func (c *fastCompiler) compileNode(n parse.Node) bool {
	switch node := n.(type) {
	case *parse.TextNode:
		c.emitStatic(string(node.Text))
		return true

	case *parse.CommentNode:
		return true

	case *parse.ActionNode:
		if node.Pipe == nil {
			return true
		}
		if len(node.Pipe.Decl) > 0 {
			// Support single variable declaration/assignment ($x := expr).
			if len(node.Pipe.Decl) != 1 {
				return false
			}
			varName := node.Pipe.Decl[0].Ident[0]
			if varName == "$" {
				return false
			}
			expr, ok := c.compilePipe(node.Pipe)
			if !ok {
				return false
			}
			slot := c.slotForVar(varName)
			c.emit(fastInstr{op: opSetVar, slot: slot, expr: expr})
			return true
		}
		expr, ok := c.compilePipe(node.Pipe)
		if !ok {
			return false
		}
		if !c.canEmitInCurrentCtx(expr) {
			return false
		}
		c.emit(fastInstr{
			op:     opEmit,
			escape: expr.kind != exprSafe,
			expr:   expr,
		})
		return true

	case *parse.IfNode:
		cond, ok := c.compilePipe(node.Pipe)
		if !ok {
			return false
		}
		savedCtx, savedTag, savedAttr := c.ctx, c.tagBuf, c.attrBuf
		jfIdx := c.emit(fastInstr{op: opJumpIfFalse, expr: cond})
		if !c.compileList(node.List) {
			return false
		}
		if node.ElseList != nil {
			ctxAfterIf, tagAfterIf, attrAfterIf := c.ctx, c.tagBuf, c.attrBuf
			jEndIdx := c.emit(fastInstr{op: opJump})
			c.code[jfIdx].target = len(c.code)
			c.ctx, c.tagBuf, c.attrBuf = savedCtx, savedTag, savedAttr
			if !c.compileList(node.ElseList) {
				return false
			}
			if !sameHTMLCtx(c.ctx, c.tagBuf, c.attrBuf, ctxAfterIf, tagAfterIf, attrAfterIf) {
				// Divergent HTML context across branches -> fall back safely.
				return false
			}
			c.flushStatic()
			c.code[jEndIdx].target = len(c.code)
		} else {
			if !sameHTMLCtx(c.ctx, c.tagBuf, c.attrBuf, savedCtx, savedTag, savedAttr) {
				return false
			}
			c.flushStatic()
			c.code[jfIdx].target = len(c.code)
		}
		return true

	case *parse.RangeNode:
		if node.Pipe == nil || len(node.Pipe.Decl) > 0 {
			// Range declarations ($i, $v := ...) fall back cleanly.
			return false
		}
		if c.scope != nil && c.scope.overlay != nil {
			// Dot changes inside range; fall back when combined with mapKV overlay.
			return false
		}
		expr, ok := c.compilePipe(node.Pipe)
		if !ok {
			return false
		}
		savedCtx, savedTag, savedAttr := c.ctx, c.tagBuf, c.attrBuf
		rbIdx := c.emit(fastInstr{op: opRangeBegin, expr: expr})
		if !c.compileList(node.List) {
			return false
		}
		if !sameHTMLCtx(c.ctx, c.tagBuf, c.attrBuf, savedCtx, savedTag, savedAttr) {
			return false
		}
		c.emit(fastInstr{op: opRangeNext, target: rbIdx + 1})
		if node.ElseList != nil {
			jDoneIdx := c.emit(fastInstr{op: opJump})
			c.code[rbIdx].target = len(c.code)
			c.ctx, c.tagBuf, c.attrBuf = savedCtx, savedTag, savedAttr
			if !c.compileList(node.ElseList) {
				return false
			}
			if !sameHTMLCtx(c.ctx, c.tagBuf, c.attrBuf, savedCtx, savedTag, savedAttr) {
				return false
			}
			c.flushStatic()
			c.code[jDoneIdx].target = len(c.code)
			return true
		}
		c.flushStatic()
		c.code[rbIdx].target = len(c.code)
		return true

	case *parse.WithNode:
		if node.Pipe == nil || len(node.Pipe.Decl) > 0 {
			return false
		}
		if c.scope != nil && c.scope.overlay != nil {
			return false
		}
		expr, ok := c.compilePipe(node.Pipe)
		if !ok {
			return false
		}
		savedCtx, savedTag, savedAttr := c.ctx, c.tagBuf, c.attrBuf
		jfIdx := c.emit(fastInstr{op: opJumpIfFalse, expr: expr})
		c.emit(fastInstr{op: opPushDot, expr: expr})
		if !c.compileList(node.List) {
			return false
		}
		c.emit(fastInstr{op: opPopDot})
		if node.ElseList != nil {
			ctxAfter, tagAfter, attrAfter := c.ctx, c.tagBuf, c.attrBuf
			jEndIdx := c.emit(fastInstr{op: opJump})
			c.code[jfIdx].target = len(c.code)
			c.ctx, c.tagBuf, c.attrBuf = savedCtx, savedTag, savedAttr
			if !c.compileList(node.ElseList) {
				return false
			}
			if !sameHTMLCtx(c.ctx, c.tagBuf, c.attrBuf, ctxAfter, tagAfter, attrAfter) {
				return false
			}
			c.flushStatic()
			c.code[jEndIdx].target = len(c.code)
		} else {
			if !sameHTMLCtx(c.ctx, c.tagBuf, c.attrBuf, savedCtx, savedTag, savedAttr) {
				return false
			}
			c.flushStatic()
			c.code[jfIdx].target = len(c.code)
		}
		return true

	case *parse.TemplateNode:
		return c.inlineTemplate(node)

	default:
		return false
	}
}

func (c *fastCompiler) inlineTemplate(node *parse.TemplateNode) bool {
	if c.depth >= maxFastInlineDepth || c.inlining[node.Name] {
		return false
	}
	sub, ok := c.trees[node.Name]
	if !ok || sub == nil || sub.Root == nil {
		return false
	}

	c.depth++
	if c.depth > c.maxDepth {
		c.maxDepth = c.depth
	}
	c.inlining[node.Name] = true
	defer func() {
		delete(c.inlining, node.Name)
		c.depth--
	}()

	// Optimize {{template "partial" mapKV "k1" v1 "k2" v2}} by overlaying keys
	// at compile time so zero maps are allocated at render time.
	if overlay, isMapKV := c.tryExtractMapKV(node.Pipe); isMapKV {
		prevScope := c.scope
		c.scope = &scopeFrame{parent: prevScope, overlay: overlay}
		ok = c.compileList(sub.Root)
		c.scope = prevScope
		return ok
	}

	if node.Pipe == nil || isSimpleDotPipe(node.Pipe) {
		return c.compileList(sub.Root)
	}

	argExpr, ok := c.compilePipe(node.Pipe)
	if !ok {
		return false
	}
	prevScope := c.scope
	c.scope = &scopeFrame{parent: prevScope, dotAlias: argExpr}
	c.emit(fastInstr{op: opPushDot, expr: argExpr})
	ok = c.compileList(sub.Root)
	c.emit(fastInstr{op: opPopDot})
	c.scope = prevScope
	return ok
}

func isSimpleDotPipe(pipe *parse.PipeNode) bool {
	if len(pipe.Cmds) != 1 || len(pipe.Cmds[0].Args) != 1 {
		return false
	}
	_, isDot := pipe.Cmds[0].Args[0].(*parse.DotNode)
	return isDot
}

func (c *fastCompiler) tryExtractMapKV(pipe *parse.PipeNode) (map[string]*fastExpr, bool) {
	if pipe == nil || len(pipe.Cmds) != 1 || len(pipe.Decl) > 0 {
		return nil, false
	}
	args := pipe.Cmds[0].Args
	if len(args) < 3 || (len(args)-1)%2 != 0 {
		return nil, false
	}
	ident, ok := args[0].(*parse.IdentifierNode)
	if !ok || ident.Ident != "mapKV" {
		return nil, false
	}
	overlay := make(map[string]*fastExpr, (len(args)-1)/2)
	for i := 1; i < len(args); i += 2 {
		keyNode, ok := args[i].(*parse.StringNode)
		if !ok {
			return nil, false
		}
		valExpr, ok := c.compileArg(args[i+1])
		if !ok {
			return nil, false
		}
		overlay[keyNode.Text] = valExpr
	}
	return overlay, true
}

func (c *fastCompiler) compilePipe(pipe *parse.PipeNode) (*fastExpr, bool) {
	if pipe == nil || len(pipe.Cmds) != 1 {
		return nil, false
	}
	return c.compileCmd(pipe.Cmds[0])
}

func (c *fastCompiler) compileCmd(cmd *parse.CommandNode) (*fastExpr, bool) {
	if cmd == nil || len(cmd.Args) == 0 {
		return nil, false
	}
	if len(cmd.Args) == 1 {
		return c.compileArg(cmd.Args[0])
	}
	ident, ok := cmd.Args[0].(*parse.IdentifierNode)
	if !ok {
		return nil, false
	}
	args := make([]*fastExpr, len(cmd.Args)-1)
	for i := 1; i < len(cmd.Args); i++ {
		e, ok := c.compileArg(cmd.Args[i])
		if !ok {
			return nil, false
		}
		args[i-1] = e
	}

	switch ident.Ident {
	case "len":
		if len(args) != 1 {
			return nil, false
		}
		return &fastExpr{kind: exprLen, args: args}, true
	case "not":
		if len(args) != 1 {
			return nil, false
		}
		return &fastExpr{kind: exprNot, args: args}, true
	case "and":
		return &fastExpr{kind: exprAnd, args: args}, true
	case "or":
		return &fastExpr{kind: exprOr, args: args}, true
	case "eq":
		if len(args) < 2 {
			return nil, false
		}
		return &fastExpr{kind: exprEq, args: args}, true
	case "ne":
		if len(args) != 2 {
			return nil, false
		}
		return &fastExpr{kind: exprNe, args: args}, true
	case "lt":
		if len(args) != 2 {
			return nil, false
		}
		return &fastExpr{kind: exprLt, args: args}, true
	case "gt":
		if len(args) != 2 {
			return nil, false
		}
		return &fastExpr{kind: exprGt, args: args}, true
	case "le":
		if len(args) != 2 {
			return nil, false
		}
		return &fastExpr{kind: exprLe, args: args}, true
	case "ge":
		if len(args) != 2 {
			return nil, false
		}
		return &fastExpr{kind: exprGe, args: args}, true
	case "index":
		if len(args) < 2 {
			return nil, false
		}
		return &fastExpr{kind: exprIndex, args: args}, true
	case "safe":
		if len(args) != 1 {
			return nil, false
		}
		return &fastExpr{kind: exprSafe, args: args}, true
	case "json":
		if len(args) != 1 {
			return nil, false
		}
		return &fastExpr{kind: exprJSON, args: args}, true
	case "contains":
		if len(args) < 2 {
			return nil, false
		}
		return &fastExpr{kind: exprContains, args: args}, true
	case "startWith":
		if len(args) < 2 {
			return nil, false
		}
		return &fastExpr{kind: exprStartWith, args: args}, true
	case "finishWith":
		if len(args) < 2 {
			return nil, false
		}
		return &fastExpr{kind: exprFinishWith, args: args}, true
	case "add":
		if len(args) != 2 {
			return nil, false
		}
		return &fastExpr{kind: exprAdd, args: args}, true
	case "printf":
		if len(args) < 1 {
			return nil, false
		}
		return &fastExpr{kind: exprPrintf, args: args}, true
	case "print":
		return &fastExpr{kind: exprPrint, args: args}, true
	default:
		// Unknown function or custom FuncMap entry -> fall back to html/template.
		return nil, false
	}
}

func (c *fastCompiler) compileArg(arg parse.Node) (*fastExpr, bool) {
	switch a := arg.(type) {
	case *parse.DotNode:
		return &fastExpr{kind: exprDot}, true
	case *parse.NilNode:
		return &fastExpr{kind: exprNil}, true
	case *parse.BoolNode:
		return &fastExpr{kind: exprLit, lit: unpackFastVal(a.True), litAny: a.True}, true
	case *parse.StringNode:
		return &fastExpr{kind: exprLit, lit: unpackFastVal(a.Text), litAny: a.Text}, true
	case *parse.NumberNode:
		if a.IsInt {
			v := int(a.Int64)
			return &fastExpr{kind: exprLit, lit: unpackFastVal(v), litAny: v}, true
		}
		if a.IsUint {
			v := uint(a.Uint64)
			return &fastExpr{kind: exprLit, lit: unpackFastVal(v), litAny: v}, true
		}
		if a.IsFloat {
			v := a.Float64
			return &fastExpr{kind: exprLit, lit: unpackFastVal(v), litAny: v}, true
		}
		return nil, false
	case *parse.FieldNode:
		return c.compileField(nil, a.Ident), true
	case *parse.VariableNode:
		if len(a.Ident) == 0 {
			return nil, false
		}
		if a.Ident[0] == "$" {
			if len(a.Ident) == 1 {
				return &fastExpr{kind: exprRoot}, true
			}
			return c.compileField(&fastExpr{kind: exprRoot}, a.Ident[1:]), true
		}
		slot, ok := c.varSlots[a.Ident[0]]
		if !ok {
			return nil, false
		}
		base := &fastExpr{kind: exprVar, slot: slot}
		if len(a.Ident) == 1 {
			return base, true
		}
		return c.compileField(base, a.Ident[1:]), true
	case *parse.PipeNode:
		return c.compilePipe(a)
	case *parse.IdentifierNode:
		return nil, false
	default:
		return nil, false
	}
}

func (c *fastCompiler) compileField(base *fastExpr, ident []string) *fastExpr {
	// If inside an inlined mapKV template, rewrite direct .Key access to the
	// caller expression with zero map allocation.
	if base == nil && c.scope != nil && c.scope.overlay != nil && len(ident) > 0 {
		if bound, ok := c.scope.overlay[ident[0]]; ok {
			if len(ident) == 1 {
				return bound
			}
			steps := make([]fastFieldStep, len(ident)-1)
			for i := 1; i < len(ident); i++ {
				steps[i-1] = fastFieldStep{name: ident[i]}
			}
			return &fastExpr{kind: exprField, base: bound, steps: steps}
		}
	}
	steps := make([]fastFieldStep, len(ident))
	for i, name := range ident {
		steps[i] = fastFieldStep{name: name}
	}
	return &fastExpr{kind: exprField, base: base, steps: steps}
}

// advanceHTMLCtx tracks HTML lexical context over static text chunks so the
// compiler can reject dynamic expressions in sensitive contexts.
func advanceHTMLCtx(ctx htmlCtx, s string, tagBuf, attrBuf *string) htmlCtx {
	i := 0
	for i < len(s) {
		switch ctx {
		case ctxText:
			idx := strings.IndexByte(s[i:], '<')
			if idx < 0 {
				return ctxText
			}
			i += idx + 1
			if strings.HasPrefix(s[i:], "!--") {
				ctx = ctxComment
				i += 3
				continue
			}
			*tagBuf = ""
			*attrBuf = ""
			ctx = ctxTagOpen

		case ctxComment:
			idx := strings.Index(s[i:], "-->")
			if idx < 0 {
				return ctxComment
			}
			i += idx + 3
			ctx = ctxText

		case ctxTagOpen:
			j := i
			for j < len(s) && s[j] != '>' && s[j] != ' ' && s[j] != '\t' && s[j] != '\n' && s[j] != '\r' && s[j] != '/' {
				j++
			}
			*tagBuf += strings.ToLower(s[i:j])
			i = j
			if i >= len(s) {
				return ctxTagOpen
			}
			if s[i] == '>' {
				i++
				if *tagBuf == "script" {
					ctx = ctxScript
				} else if *tagBuf == "style" {
					ctx = ctxStyle
				} else {
					ctx = ctxText
				}
				continue
			}
			ctx = ctxAttrUnquoted
			*attrBuf = ""

		case ctxAttrUnquoted:
			ch := s[i]
			i++
			switch ch {
			case '>':
				if *tagBuf == "script" {
					ctx = ctxScript
				} else if *tagBuf == "style" {
					ctx = ctxStyle
				} else {
					ctx = ctxText
				}
			case ' ', '\t', '\n', '\r', '/':
				*attrBuf = ""
			case '=':
				for i < len(s) && (s[i] == ' ' || s[i] == '\t' || s[i] == '\n' || s[i] == '\r') {
					i++
				}
				if i < len(s) {
					if s[i] == '"' {
						i++
						ctx = ctxAttrDouble
					} else if s[i] == '\'' {
						i++
						ctx = ctxAttrSingle
					}
				}
			default:
				*attrBuf += string(ch)
			}

		case ctxAttrDouble:
			idx := strings.IndexByte(s[i:], '"')
			if idx < 0 {
				return ctxAttrDouble
			}
			i += idx + 1
			*attrBuf = ""
			ctx = ctxAttrUnquoted

		case ctxAttrSingle:
			idx := strings.IndexByte(s[i:], '\'')
			if idx < 0 {
				return ctxAttrSingle
			}
			i += idx + 1
			*attrBuf = ""
			ctx = ctxAttrUnquoted

		case ctxScript:
			lower := strings.ToLower(s[i:])
			idx := strings.Index(lower, "</script")
			if idx < 0 {
				return ctxScript
			}
			end := strings.IndexByte(s[i+idx:], '>')
			if end < 0 {
				return ctxUnsafe
			}
			i += idx + end + 1
			*tagBuf = ""
			ctx = ctxText

		case ctxStyle:
			lower := strings.ToLower(s[i:])
			idx := strings.Index(lower, "</style")
			if idx < 0 {
				return ctxStyle
			}
			end := strings.IndexByte(s[i+idx:], '>')
			if end < 0 {
				return ctxUnsafe
			}
			i += idx + end + 1
			*tagBuf = ""
			ctx = ctxText

		default:
			return ctxUnsafe
		}
	}
	return ctx
}

// render executes the compiled bytecode into a pooled fastVMState and returns it.
// The caller must call releaseFastVM(vm) after writing vm.buf.
func (ft *fastTemplate) render(rootData any) *fastVMState {
	vm := acquireFastVM(ft.numVars)
	root := unpackFastVal(rootData)
	vm.dots = append(vm.dots, root)

	code := ft.code
	buf := vm.buf

	for pc := 0; pc < len(code); pc++ {
		inst := &code[pc]
		switch inst.op {
		case opStatic:
			buf = append(buf, inst.static...)

		case opEmit:
			dot := vm.dots[len(vm.dots)-1]
			val := evalExpr(inst.expr, root, dot, vm.vars)
			buf = appendFastVal(buf, val, inst.escape)

		case opSetVar:
			dot := vm.dots[len(vm.dots)-1]
			vm.vars[inst.slot] = evalExpr(inst.expr, root, dot, vm.vars)

		case opJump:
			pc = inst.target - 1

		case opJumpIfFalse:
			dot := vm.dots[len(vm.dots)-1]
			if !evalExpr(inst.expr, root, dot, vm.vars).isTruthy() {
				pc = inst.target - 1
			}

		case opPushDot:
			dot := vm.dots[len(vm.dots)-1]
			vm.dots = append(vm.dots, evalExpr(inst.expr, root, dot, vm.vars))

		case opPopDot:
			vm.dots = vm.dots[:len(vm.dots)-1]

		case opRangeBegin:
			dot := vm.dots[len(vm.dots)-1]
			val := evalExpr(inst.expr, root, dot, vm.vars)
			loop, elem, ok := startFastLoop(val)
			if !ok {
				pc = inst.target - 1
				continue
			}
			vm.loops = append(vm.loops, loop)
			vm.dots = append(vm.dots, elem)

		case opRangeNext:
			l := &vm.loops[len(vm.loops)-1]
			l.idx++
			if l.idx >= l.count {
				vm.loops = vm.loops[:len(vm.loops)-1]
				vm.dots = vm.dots[:len(vm.dots)-1]
				continue
			}
			vm.dots[len(vm.dots)-1] = nextFastLoopElem(l)
			pc = inst.target - 1
		}
	}

	vm.buf = buf
	return vm
}

func startFastLoop(val fastVal) (fastLoop, fastVal, bool) {
	if val.ft == nil {
		return fastLoop{}, fastVal{}, false
	}

	// Fast path: direct slice memory iteration (zero alloc, zero reflect).
	if val.ft.kind == reflect.Slice && val.ptr != nil && !val.ft.direct && val.ft.elem != nil {
		sh := (*fastSliceHeader)(val.ptr)
		if sh.len == 0 {
			return fastLoop{}, fastVal{}, false
		}
		l := fastLoop{
			val:     val,
			idx:     0,
			count:   sh.len,
			isSlice: true,
			data:    sh.data,
			elemFT:  val.ft.elem,
		}
		return l, sliceElemAt(l.data, 0, l.elemFT), true
	}

	// Cold path: maps, arrays, channels, or non-addressable slices.
	v := val.toAny()
	if v == nil {
		return fastLoop{}, fastVal{}, false
	}
	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Slice, reflect.Array:
		n := rv.Len()
		if n == 0 {
			return fastLoop{}, fastVal{}, false
		}
		l := fastLoop{val: val, idx: 0, count: n, rv: rv}
		return l, unpackFastVal(rv.Index(0).Interface()), true
	case reflect.Map:
		keys := rv.MapKeys()
		if len(keys) == 0 {
			return fastLoop{}, fastVal{}, false
		}
		l := fastLoop{val: val, idx: 0, count: len(keys), rv: rv, mapKeys: keys, isMap: true}
		return l, unpackFastVal(rv.MapIndex(keys[0]).Interface()), true
	default:
		return fastLoop{}, fastVal{}, false
	}
}

func nextFastLoopElem(l *fastLoop) fastVal {
	if l.isSlice {
		return sliceElemAt(l.data, l.idx, l.elemFT)
	}
	if l.isMap {
		return unpackFastVal(l.rv.MapIndex(l.mapKeys[l.idx]).Interface())
	}
	return unpackFastVal(l.rv.Index(l.idx).Interface())
}

func sliceElemAt(data unsafe.Pointer, idx int, elemFT *fastType) fastVal {
	ep := unsafe.Add(data, uintptr(idx)*elemFT.size)
	if elemFT.kind == reflect.Ptr {
		p := *(*unsafe.Pointer)(ep)
		if p == nil {
			return fastVal{}
		}
		if elemFT.elem != nil && elemFT.elem.kind != reflect.Ptr && elemFT.elem.kind != reflect.Map && elemFT.elem.kind != reflect.Interface {
			return fastVal{ft: elemFT.elem, ptr: p}
		}
		return fastVal{ft: elemFT, raw: reflect.NewAt(elemFT.typ, ep).Elem().Interface()}
	}
	if elemFT.kind == reflect.Interface {
		return unpackFastVal(*(*any)(ep))
	}
	return fastVal{ft: elemFT, ptr: ep}
}

func evalExpr(e *fastExpr, root, dot fastVal, vars []fastVal) fastVal {
	switch e.kind {
	case exprNil:
		return fastVal{}
	case exprDot:
		return dot
	case exprRoot:
		return root
	case exprVar:
		return vars[e.slot]
	case exprLit:
		return e.lit
	case exprField:
		cur := dot
		if e.base != nil {
			cur = evalExpr(e.base, root, dot, vars)
		}
		for i := range e.steps {
			var ok bool
			cur, ok = cur.lookupField(e.steps[i].name, &e.steps[i].ic)
			if !ok {
				return fastVal{}
			}
		}
		return cur
	case exprLen:
		n, _ := evalExpr(e.args[0], root, dot, vars).fastLen()
		return unpackFastVal(n)
	case exprNot:
		b := !evalExpr(e.args[0], root, dot, vars).isTruthy()
		return unpackFastVal(b)
	case exprAnd:
		var last fastVal
		for _, a := range e.args {
			last = evalExpr(a, root, dot, vars)
			if !last.isTruthy() {
				return last
			}
		}
		return last
	case exprOr:
		var last fastVal
		for _, a := range e.args {
			last = evalExpr(a, root, dot, vars)
			if last.isTruthy() {
				return last
			}
		}
		return last
	case exprEq:
		first := evalExpr(e.args[0], root, dot, vars)
		for _, a := range e.args[1:] {
			if evalEqual(first, evalExpr(a, root, dot, vars)) {
				return unpackFastVal(true)
			}
		}
		return unpackFastVal(false)
	case exprNe:
		return unpackFastVal(!evalEqual(evalExpr(e.args[0], root, dot, vars), evalExpr(e.args[1], root, dot, vars)))
	case exprLt:
		c, ok := evalCompare(evalExpr(e.args[0], root, dot, vars), evalExpr(e.args[1], root, dot, vars))
		return unpackFastVal(ok && c < 0)
	case exprGt:
		c, ok := evalCompare(evalExpr(e.args[0], root, dot, vars), evalExpr(e.args[1], root, dot, vars))
		return unpackFastVal(ok && c > 0)
	case exprLe:
		c, ok := evalCompare(evalExpr(e.args[0], root, dot, vars), evalExpr(e.args[1], root, dot, vars))
		return unpackFastVal(ok && c <= 0)
	case exprGe:
		c, ok := evalCompare(evalExpr(e.args[0], root, dot, vars), evalExpr(e.args[1], root, dot, vars))
		return unpackFastVal(ok && c >= 0)
	case exprIndex:
		cur := evalExpr(e.args[0], root, dot, vars)
		for _, keyExpr := range e.args[1:] {
			cur = evalIndex(cur, evalExpr(keyExpr, root, dot, vars))
		}
		return cur
	case exprSafe:
		v := evalExpr(e.args[0], root, dot, vars)
		if v.ft != nil && v.ft.kind == reflect.String && v.ptr != nil && !v.ft.direct {
			return unpackFastVal(template.HTML(*(*string)(v.ptr)))
		}
		if s, ok := v.toAny().(string); ok {
			return unpackFastVal(template.HTML(s))
		}
		return v
	case exprJSON:
		v := evalExpr(e.args[0], root, dot, vars).toAny()
		d, err := jsonencdec.DefaultMarshalIndent(v, "", "\t")
		if err != nil {
			return unpackFastVal("cannot marshal data")
		}
		return unpackFastVal(string(d))
	case exprContains:
		s := strings.ToLower(valAsString(evalExpr(e.args[0], root, dot, vars)))
		for _, a := range e.args[1:] {
			if strings.Contains(s, valAsString(evalExpr(a, root, dot, vars))) {
				return unpackFastVal(true)
			}
		}
		return unpackFastVal(false)
	case exprStartWith:
		s := strings.ToLower(valAsString(evalExpr(e.args[0], root, dot, vars)))
		for _, a := range e.args[1:] {
			if strings.HasPrefix(s, valAsString(evalExpr(a, root, dot, vars))) {
				return unpackFastVal(true)
			}
		}
		return unpackFastVal(false)
	case exprFinishWith:
		s := strings.ToLower(valAsString(evalExpr(e.args[0], root, dot, vars)))
		for _, a := range e.args[1:] {
			if strings.HasSuffix(s, valAsString(evalExpr(a, root, dot, vars))) {
				return unpackFastVal(true)
			}
		}
		return unpackFastVal(false)
	case exprAdd:
		a, okA := valAsInt64(evalExpr(e.args[0], root, dot, vars))
		b, okB := valAsInt64(evalExpr(e.args[1], root, dot, vars))
		if okA && okB {
			return unpackFastVal(int(a + b))
		}
		return fastVal{}
	case exprPrintf:
		fmtStr := valAsString(evalExpr(e.args[0], root, dot, vars))
		fargs := make([]any, len(e.args)-1)
		for i := 1; i < len(e.args); i++ {
			fargs[i-1] = evalExpr(e.args[i], root, dot, vars).toAny()
		}
		return unpackFastVal(fmt.Sprintf(fmtStr, fargs...))
	case exprPrint:
		fargs := make([]any, len(e.args))
		for i := range e.args {
			fargs[i] = evalExpr(e.args[i], root, dot, vars).toAny()
		}
		return unpackFastVal(fmt.Sprint(fargs...))
	default:
		return fastVal{}
	}
}

func valAsString(fv fastVal) string {
	if fv.ft != nil && fv.ft.kind == reflect.String && fv.ptr != nil && !fv.ft.direct {
		return *(*string)(fv.ptr)
	}
	if s, ok := fv.toAny().(string); ok {
		return s
	}
	return fmt.Sprint(fv.toAny())
}

func valAsInt64(fv fastVal) (int64, bool) {
	if fv.ft == nil {
		return 0, false
	}
	if fv.ptr != nil && !fv.ft.direct {
		switch fv.ft.kind {
		case reflect.Int:
			return int64(*(*int)(fv.ptr)), true
		case reflect.Int8:
			return int64(*(*int8)(fv.ptr)), true
		case reflect.Int16:
			return int64(*(*int16)(fv.ptr)), true
		case reflect.Int32:
			return int64(*(*int32)(fv.ptr)), true
		case reflect.Int64:
			return *(*int64)(fv.ptr), true
		}
	}
	switch x := fv.toAny().(type) {
	case int:
		return int64(x), true
	case int64:
		return x, true
	case int32:
		return int64(x), true
	case int16:
		return int64(x), true
	case int8:
		return int64(x), true
	}
	return 0, false
}

func evalEqual(a, b fastVal) bool {
	// Zero-alloc fast paths for string, int, bool.
	if a.ft != nil && b.ft != nil && a.ptr != nil && b.ptr != nil && !a.ft.direct && !b.ft.direct {
		if a.ft.kind == reflect.String && b.ft.kind == reflect.String {
			return *(*string)(a.ptr) == *(*string)(b.ptr)
		}
		if a.ft.kind == reflect.Bool && b.ft.kind == reflect.Bool {
			return *(*bool)(a.ptr) == *(*bool)(b.ptr)
		}
	}
	if ia, okA := valAsInt64(a); okA {
		if ib, okB := valAsInt64(b); okB {
			return ia == ib
		}
	}
	va, vb := a.toAny(), b.toAny()
	if va == nil || vb == nil {
		return va == vb
	}
	return reflect.DeepEqual(va, vb)
}

func evalCompare(a, b fastVal) (int, bool) {
	if ia, okA := valAsInt64(a); okA {
		if ib, okB := valAsInt64(b); okB {
			switch {
			case ia < ib:
				return -1, true
			case ia > ib:
				return 1, true
			default:
				return 0, true
			}
		}
	}
	if a.ft != nil && b.ft != nil && a.ft.kind == reflect.String && b.ft.kind == reflect.String {
		sa, sb := valAsString(a), valAsString(b)
		switch {
		case sa < sb:
			return -1, true
		case sa > sb:
			return 1, true
		default:
			return 0, true
		}
	}
	return 0, false
}

func evalIndex(target, key fastVal) fastVal {
	if target.ft == nil {
		return fastVal{}
	}
	if target.ft.isMapStrAny {
		var m map[string]any
		if target.raw != nil {
			m = target.raw.(map[string]any)
		} else if target.ptr != nil {
			m = *(*map[string]any)(target.ptr)
		}
		return unpackFastVal(m[valAsString(key)])
	}
	if target.ft.kind == reflect.Slice && target.ptr != nil && !target.ft.direct && target.ft.elem != nil {
		if i, ok := valAsInt64(key); ok {
			sh := (*fastSliceHeader)(target.ptr)
			if i >= 0 && int(i) < sh.len {
				return sliceElemAt(sh.data, int(i), target.ft.elem)
			}
			return fastVal{}
		}
	}
	tv := target.toAny()
	kv := key.toAny()
	if tv == nil || kv == nil {
		return fastVal{}
	}
	rv := reflect.ValueOf(tv)
	switch rv.Kind() {
	case reflect.Slice, reflect.Array, reflect.String:
		if i, ok := valAsInt64(key); ok && i >= 0 && int(i) < rv.Len() {
			return unpackFastVal(rv.Index(int(i)).Interface())
		}
	case reflect.Map:
		rkv := reflect.ValueOf(kv)
		if rkv.Type().AssignableTo(rv.Type().Key()) {
			mv := rv.MapIndex(rkv)
			if mv.IsValid() {
				return unpackFastVal(mv.Interface())
			}
		}
	}
	return fastVal{}
}
