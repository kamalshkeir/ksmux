package ksmux

import (
	"encoding/json"
	"fmt"
	"html/template"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"text/template/parse"
	"time"
	"unsafe"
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
	ctxScriptStrDouble
	ctxScriptStrSingle
	ctxScriptLineComment
	ctxScriptBlockComment
	ctxStyle
	ctxComment
	ctxTagOpen
	ctxUnsafe
)

type emitMode uint8

const (
	emitHTML emitMode = iota
	emitRaw
	emitURLStart
	emitURL
	emitJSString
	emitJSAttrString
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
	op      opCode
	mode    emitMode
	target  int // jump target PC
	slot    int // local variable slot (opSetVar)
	keySlot int // loop key/index slot (opRangeBegin), -1 if unused
	valSlot int // loop value slot (opRangeBegin), -1 if unused
	static  []byte
	expr    *fastExpr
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
	exprDate
	exprJSTime
	exprSlug
	exprTruncate
	exprUUID
	exprCSRFToken
	exprCustomFunc
	exprCall
	exprMethodCall
)

type fastFieldStep struct {
	name string
	ic   atomic.Pointer[fieldCacheEntry]
}

type fastExpr struct {
	kind       exprKind
	base       *fastExpr       // nil means current dot for exprField
	steps      []fastFieldStep // field/key path for exprField
	slot       int             // variable slot for exprVar
	lit        fastVal         // pre-unpacked literal for exprLit
	litAny     any             // original literal value
	args       []*fastExpr
	methodName string        // method name for exprMethodCall
	customFn   reflect.Value // pre-resolved FuncMap entry for exprCustomFunc
	fnVariadic bool
	fnHasErr   bool
}

type fastTemplate struct {
	code     []fastInstr
	numVars  int
	maxDepth int
}

type fastLoop struct {
	val     fastVal
	idx     int
	count   int
	keySlot int
	valSlot int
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
	buf           []byte
	dots          []fastVal
	vars          []fastVal
	loops         []fastLoop
	globals       []fastVal
	pooledGlobals []any
}

var (
	typeJS       = reflect.TypeOf(template.JS(""))
	typeJSStr    = reflect.TypeOf(template.JSStr(""))
	typeURL      = reflect.TypeOf(template.URL(""))
	typeCSS      = reflect.TypeOf(template.CSS(""))
	typeHTMLAttr = reflect.TypeOf(template.HTMLAttr(""))
	typeSrcset   = reflect.TypeOf(template.Srcset(""))
	typeError    = reflect.TypeOf((*error)(nil)).Elem()
)

var fastVMPool = sync.Pool{
	New: func() any {
		return &fastVMState{
			buf:           make([]byte, 0, 2048),
			dots:          make([]fastVal, 0, 8),
			vars:          make([]fastVal, 0, 8),
			loops:         make([]fastLoop, 0, 4),
			globals:       make([]fastVal, 0, 4),
			pooledGlobals: make([]any, 0, 4),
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
	vm.globals = vm.globals[:0]
	vm.pooledGlobals = vm.pooledGlobals[:0]
	return vm
}

func releaseFastVM(vm *fastVMState) {
	if vm == nil {
		return
	}
	clear(vm.dots)
	clear(vm.vars)
	clear(vm.loops)
	clear(vm.globals)
	clear(vm.pooledGlobals)
	vm.dots = vm.dots[:0]
	vm.vars = vm.vars[:0]
	vm.loops = vm.loops[:0]
	vm.globals = vm.globals[:0]
	vm.pooledGlobals = vm.pooledGlobals[:0]
	if cap(vm.buf) <= maxFastVMBufCap {
		vm.buf = vm.buf[:0]
		fastVMPool.Put(vm)
	}
}

// compileFastTemplate lowers a parsed html/template into flat bytecode with
// inlined define/template blocks. When compilation cannot guarantee parity or
// safety, it returns (nil, false) and callers fall back to html/template.
func compileFastTemplate(t *template.Template) (*fastTemplate, bool) {
	ft, reason := compileFastTemplateWithReason(t)
	return ft, reason == ""
}

func compileFastTemplateWithReason(t *template.Template) (*fastTemplate, string) {
	if t == nil || t.Tree == nil || t.Tree.Root == nil {
		return nil, "empty template tree"
	}

	trees := make(map[string]*parse.Tree, len(t.Templates()))
	for _, sub := range t.Templates() {
		if sub != nil && sub.Tree != nil {
			trees[sub.Name()] = sub.Tree
		}
	}

	c := &fastCompiler{
		trees:       trees,
		funcMap:     functions,
		varSlots:    make(map[string]int),
		varOverlays: make(map[string]map[string]*fastExpr),
		virtualVars: scanVirtualMapKVVars(t.Tree.Root),
		inlining:    make(map[string]bool),
		ctx:         ctxText,
	}

	if !c.compileList(t.Tree.Root) {
		if c.reason == "" {
			return nil, "unsupported construct"
		}
		return nil, c.reason
	}
	c.flushStatic()

	return &fastTemplate{
		code:     c.code,
		numVars:  c.numVars,
		maxDepth: c.maxDepth,
	}, ""
}

type scopeFrame struct {
	parent   *scopeFrame
	dotAlias *fastExpr
	// overlay maps virtual field names (from inlined mapKV calls or virtualized
	// mapKV variables) directly to pre-evaluated VM var expressions so no map is
	// allocated at render time.
	overlay map[string]*fastExpr
	// rootOverlay preserves "$" field lookups inside an inlined mapKV template
	// even when "." changes inside a nested range or with block.
	rootOverlay map[string]*fastExpr
}

type fastCompiler struct {
	trees       map[string]*parse.Tree
	funcMap     template.FuncMap
	code        []fastInstr
	pending     []byte
	varSlots    map[string]int
	varOverlays map[string]map[string]*fastExpr
	virtualVars map[string]bool
	numVars     int
	inlining    map[string]bool
	depth       int
	maxDepth    int
	ctx         htmlCtx
	tagBuf      string
	attrBuf     string
	attrStart   bool
	attrJSStr   byte
	attrJSEsc   bool
	jsEsc       bool
	scope       *scopeFrame
	reason      string
}

func (c *fastCompiler) fail(msg string) bool {
	if c.reason == "" {
		c.reason = msg
	}
	return false
}

func (c *fastCompiler) emitStatic(s string) {
	if len(s) == 0 {
		return
	}
	c.pending = append(c.pending, s...)
	c.ctx = advanceHTMLCtx(c.ctx, s, &c.tagBuf, &c.attrBuf, &c.attrStart, &c.attrJSStr, &c.attrJSEsc, &c.jsEsc)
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

func (c *fastCompiler) newLoopSlot(name string) int {
	idx := c.numVars
	c.numVars++
	c.varSlots[name] = idx
	return idx
}

func (c *fastCompiler) emitModeForCurrentCtx(e *fastExpr) (emitMode, bool) {
	switch c.ctx {
	case ctxText:
		if e.kind == exprSafe {
			return emitRaw, true
		}
		return emitHTML, true
	case ctxAttrDouble, ctxAttrSingle:
		attr := strings.ToLower(c.attrBuf)
		if isEventAttr(attr) {
			if e.kind == exprSafe {
				return emitHTML, c.fail("safe expr in event attribute: " + attr)
			}
			if c.attrJSStr != 0 {
				return emitJSAttrString, true
			}
			return emitHTML, c.fail("blocked attribute: " + attr)
		}
		if isBlockedAttr(attr) {
			return emitHTML, c.fail("blocked attribute: " + attr)
		}
		if isURLAttr(attr) {
			if e.kind == exprSafe {
				return emitHTML, c.fail("safe expr in url attribute: " + attr)
			}
			if c.attrStart {
				c.attrStart = false
				return emitURLStart, true
			}
			return emitURL, true
		}
		if e.kind == exprSafe {
			return emitRaw, true
		}
		return emitHTML, true
	case ctxScriptStrDouble, ctxScriptStrSingle:
		if e.kind == exprSafe {
			return emitHTML, c.fail("safe expr in script string")
		}
		return emitJSString, true
	default:
		// ctxScript (bare JS), ctxStyle, ctxAttrUnquoted, ctxComment, ctxTagOpen,
		// script comments, and ctxUnsafe fall back to html/template.
		return emitHTML, c.fail("unsupported html context: " + htmlCtxName(c.ctx))
	}
}

func htmlCtxName(ctx htmlCtx) string {
	switch ctx {
	case ctxText:
		return "text"
	case ctxAttrDouble:
		return "attr-double"
	case ctxAttrSingle:
		return "attr-single"
	case ctxAttrUnquoted:
		return "attr-unquoted"
	case ctxScript:
		return "script"
	case ctxScriptStrDouble, ctxScriptStrSingle:
		return "script-string"
	case ctxScriptLineComment, ctxScriptBlockComment:
		return "script-comment"
	case ctxStyle:
		return "style"
	case ctxComment:
		return "html-comment"
	case ctxTagOpen:
		return "tag-open"
	default:
		return "unsafe"
	}
}

func isSafeBoolAttrName(name string) bool {
	if len(name) == 0 {
		return false
	}
	for i := 0; i < len(name); i++ {
		ch := name[i]
		isAlphaNum := (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9')
		if !isAlphaNum && ch != '-' && ch != '_' {
			return false
		}
	}
	lower := strings.ToLower(name)
	return !isBlockedAttr(lower) && !isURLAttr(lower)
}

func isURLAttr(attr string) bool {
	switch attr {
	case "href", "src", "action", "formaction", "data", "poster", "cite":
		return true
	default:
		return false
	}
}

func isEventAttr(attr string) bool {
	return strings.HasPrefix(attr, "on")
}

func isBlockedAttr(attr string) bool {
	if isEventAttr(attr) {
		return true
	}
	switch attr {
	case "style", "srcdoc", "srcset":
		return true
	default:
		return false
	}
}

func sameHTMLCtx(c1 htmlCtx, t1, a1 string, c2 htmlCtx, t2, a2 string) bool {
	if c1 != c2 {
		return false
	}
	if c1 == ctxAttrDouble || c1 == ctxAttrSingle || c1 == ctxAttrUnquoted || c1 == ctxTagOpen {
		return t1 == t2 && a1 == a2
	}
	return true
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
			if len(node.Pipe.Decl) != 1 {
				return false
			}
			varName := node.Pipe.Decl[0].Ident[0]
			if varName == "$" {
				return false
			}
			if !node.Pipe.IsAssign && c.virtualVars[varName] {
				if pairs, ok := extractMapKVPairsFromDecl(node.Pipe); ok {
					overlay, ok := c.compileMapKVPairsToSlots(pairs)
					if !ok {
						return false
					}
					c.varOverlays[varName] = overlay
					delete(c.varSlots, varName)
					return true
				}
			}
			expr, ok := c.compilePipe(node.Pipe)
			if !ok {
				return false
			}
			var slot int
			if node.Pipe.IsAssign {
				existing, exists := c.varSlots[varName]
				if !exists {
					return false
				}
				slot = existing
			} else {
				delete(c.varOverlays, varName)
				slot = c.newLoopSlot(varName)
			}
			c.emit(fastInstr{op: opSetVar, slot: slot, expr: expr})
			return true
		}
		expr, ok := c.compilePipe(node.Pipe)
		if !ok {
			return false
		}
		mode, ok := c.emitModeForCurrentCtx(expr)
		if !ok {
			return false
		}
		c.emit(fastInstr{
			op:   opEmit,
			mode: mode,
			expr: expr,
		})
		return true

	case *parse.IfNode:
		if node.Pipe == nil || len(node.Pipe.Decl) > 0 {
			return false
		}
		cond, ok := c.compilePipe(node.Pipe)
		if !ok {
			return false
		}
		savedCtx, savedTag, savedAttr := c.ctx, c.tagBuf, c.attrBuf
		savedAttrStart, savedAttrJSStr, savedAttrJSEsc, savedJSEsc := c.attrStart, c.attrJSStr, c.attrJSEsc, c.jsEsc
		savedVars, savedOverlays := c.snapshotLexicalVars()
		jfIdx := c.emit(fastInstr{op: opJumpIfFalse, expr: cond})
		if !c.compileList(node.List) {
			return false
		}
		c.restoreLexicalVars(savedVars, savedOverlays)
		if node.ElseList != nil {
			ctxAfterIf, tagAfterIf, attrAfterIf := c.ctx, c.tagBuf, c.attrBuf
			jEndIdx := c.emit(fastInstr{op: opJump})
			c.code[jfIdx].target = len(c.code)
			c.ctx, c.tagBuf, c.attrBuf = savedCtx, savedTag, savedAttr
			c.attrStart, c.attrJSStr, c.attrJSEsc, c.jsEsc = savedAttrStart, savedAttrJSStr, savedAttrJSEsc, savedJSEsc
			elseVars, elseOverlays := c.snapshotLexicalVars()
			if !c.compileList(node.ElseList) {
				return false
			}
			c.restoreLexicalVars(elseVars, elseOverlays)
			if !sameHTMLCtx(c.ctx, c.tagBuf, c.attrBuf, ctxAfterIf, tagAfterIf, attrAfterIf) {
				if c.ctx == ctxAttrUnquoted && ctxAfterIf == ctxAttrUnquoted && c.tagBuf == tagAfterIf &&
					(c.attrBuf == "" || isSafeBoolAttrName(c.attrBuf)) && (attrAfterIf == "" || isSafeBoolAttrName(attrAfterIf)) {
					c.attrBuf = ""
				} else {
					return c.fail("divergent html context in if/else")
				}
			}
			c.flushStatic()
			c.code[jEndIdx].target = len(c.code)
		} else {
			if !sameHTMLCtx(c.ctx, c.tagBuf, c.attrBuf, savedCtx, savedTag, savedAttr) {
				// Allow static boolean HTML attributes (e.g. {{if .Cond}}selected{{end}}).
				if c.ctx == ctxAttrUnquoted && savedCtx == ctxAttrUnquoted && c.tagBuf == savedTag &&
					savedAttr == "" && isSafeBoolAttrName(c.attrBuf) {
					c.attrBuf = ""
				} else {
					return c.fail("divergent html context in if")
				}
			}
			c.flushStatic()
			c.code[jfIdx].target = len(c.code)
		}
		return true

	case *parse.RangeNode:
		if node.Pipe == nil || len(node.Pipe.Decl) > 2 || node.Pipe.IsAssign {
			return false
		}
		expr, ok := c.compilePipe(node.Pipe)
		if !ok {
			return false
		}
		keySlot, valSlot := -1, -1
		savedVars, savedOverlays := c.snapshotLexicalVars()
		if len(node.Pipe.Decl) > 0 {
			if len(node.Pipe.Decl) == 1 {
				name := node.Pipe.Decl[0].Ident[0]
				if name == "$" {
					return false
				}
				delete(c.varOverlays, name)
				valSlot = c.newLoopSlot(name)
			} else {
				kName := node.Pipe.Decl[0].Ident[0]
				vName := node.Pipe.Decl[1].Ident[0]
				if kName == "$" || vName == "$" {
					return false
				}
				delete(c.varOverlays, kName)
				delete(c.varOverlays, vName)
				keySlot = c.newLoopSlot(kName)
				valSlot = c.newLoopSlot(vName)
			}
		}

		savedCtx, savedTag, savedAttr := c.ctx, c.tagBuf, c.attrBuf
		savedAttrStart, savedJSEsc := c.attrStart, c.jsEsc
		rbIdx := c.emit(fastInstr{op: opRangeBegin, expr: expr, keySlot: keySlot, valSlot: valSlot})
		prevScope := c.scope
		if prevScope != nil && prevScope.overlay != nil {
			c.scope = &scopeFrame{parent: prevScope, rootOverlay: prevScope.rootOverlay}
		}
		if !c.compileList(node.List) {
			c.scope = prevScope
			return false
		}
		c.scope = prevScope
		c.restoreLexicalVars(savedVars, savedOverlays)
		if !sameHTMLCtx(c.ctx, c.tagBuf, c.attrBuf, savedCtx, savedTag, savedAttr) {
			return false
		}
		c.emit(fastInstr{op: opRangeNext, target: rbIdx + 1})
		if node.ElseList != nil {
			jDoneIdx := c.emit(fastInstr{op: opJump})
			c.code[rbIdx].target = len(c.code)
			c.ctx, c.tagBuf, c.attrBuf = savedCtx, savedTag, savedAttr
			c.attrStart, c.jsEsc = savedAttrStart, savedJSEsc
			elseVars, elseOverlays := c.snapshotLexicalVars()
			if !c.compileList(node.ElseList) {
				return false
			}
			c.restoreLexicalVars(elseVars, elseOverlays)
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
		expr, ok := c.compilePipe(node.Pipe)
		if !ok {
			return false
		}
		savedCtx, savedTag, savedAttr := c.ctx, c.tagBuf, c.attrBuf
		savedAttrStart, savedJSEsc := c.attrStart, c.jsEsc
		jfIdx := c.emit(fastInstr{op: opJumpIfFalse, expr: expr})
		c.emit(fastInstr{op: opPushDot, expr: expr})
		savedVars, savedOverlays := c.snapshotLexicalVars()
		prevScope := c.scope
		if prevScope != nil && prevScope.overlay != nil {
			c.scope = &scopeFrame{parent: prevScope, rootOverlay: prevScope.rootOverlay}
		}
		if !c.compileList(node.List) {
			c.scope = prevScope
			return false
		}
		c.scope = prevScope
		c.restoreLexicalVars(savedVars, savedOverlays)
		c.emit(fastInstr{op: opPopDot})
		if node.ElseList != nil {
			ctxAfter, tagAfter, attrAfter := c.ctx, c.tagBuf, c.attrBuf
			jEndIdx := c.emit(fastInstr{op: opJump})
			c.code[jfIdx].target = len(c.code)
			c.ctx, c.tagBuf, c.attrBuf = savedCtx, savedTag, savedAttr
			c.attrStart, c.jsEsc = savedAttrStart, savedJSEsc
			elseVars, elseOverlays := c.snapshotLexicalVars()
			if !c.compileList(node.ElseList) {
				return false
			}
			c.restoreLexicalVars(elseVars, elseOverlays)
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

func (c *fastCompiler) snapshotLexicalVars() (map[string]int, map[string]map[string]*fastExpr) {
	sv := make(map[string]int, len(c.varSlots))
	for k, v := range c.varSlots {
		sv[k] = v
	}
	so := make(map[string]map[string]*fastExpr, len(c.varOverlays))
	for k, v := range c.varOverlays {
		so[k] = v
	}
	return sv, so
}

func (c *fastCompiler) restoreLexicalVars(sv map[string]int, so map[string]map[string]*fastExpr) {
	c.varSlots = sv
	c.varOverlays = so
}

func (c *fastCompiler) compileInlinedSubTree(subRoot *parse.ListNode, nextScope *scopeFrame) bool {
	prevScope := c.scope
	prevSlots := c.varSlots
	prevOverlays := c.varOverlays
	prevVirtual := c.virtualVars

	c.scope = nextScope
	c.varSlots = make(map[string]int)
	c.varOverlays = make(map[string]map[string]*fastExpr)
	c.virtualVars = scanVirtualMapKVVars(subRoot)

	ok := c.compileList(subRoot)

	c.virtualVars = prevVirtual
	c.varOverlays = prevOverlays
	c.varSlots = prevSlots
	c.scope = prevScope
	return ok
}

func (c *fastCompiler) inlineTemplate(node *parse.TemplateNode) bool {
	if c.depth >= maxFastInlineDepth {
		return c.fail("template inline depth exceeded: " + node.Name)
	}
	if c.inlining[node.Name] {
		return c.fail("recursive template: " + node.Name)
	}
	sub, ok := c.trees[node.Name]
	if !ok || sub == nil || sub.Root == nil {
		return c.fail("missing template: " + node.Name)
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

	// 1. Optimize {{template "partial" $reqData}} where $reqData is a virtualized mapKV binding.
	if varName, isSingleVar := extractSingleVarPipe(node.Pipe); isSingleVar {
		if overlay, exists := c.varOverlays[varName]; exists {
			return c.compileInlinedSubTree(sub.Root, &scopeFrame{
				parent:      c.scope,
				overlay:     overlay,
				rootOverlay: overlay,
			})
		}
	}

	// 2. Optimize {{template "partial" mapKV "k1" v1 ...}} and {{template "partial" (mapKV ...)}}
	// by evaluating values once into pooled VM var slots with zero map allocation.
	if overlay, isMapKV := c.tryExtractMapKV(node.Pipe); isMapKV {
		return c.compileInlinedSubTree(sub.Root, &scopeFrame{
			parent:      c.scope,
			overlay:     overlay,
			rootOverlay: overlay,
		})
	}

	if node.Pipe == nil {
		// {{template "partial"}} with nil dot: clear any caller overlay.
		c.emit(fastInstr{op: opPushDot, expr: &fastExpr{kind: exprNil}})
		ok = c.compileInlinedSubTree(sub.Root, &scopeFrame{parent: c.scope})
		c.emit(fastInstr{op: opPopDot})
		return ok
	}

	if isSimpleDotPipe(node.Pipe) {
		if c.scope != nil && c.scope.overlay != nil {
			return c.compileInlinedSubTree(sub.Root, &scopeFrame{
				parent:      c.scope,
				overlay:     c.scope.overlay,
				rootOverlay: c.scope.overlay,
			})
		}
		return c.compileInlinedSubTree(sub.Root, c.scope)
	}

	argExpr, ok := c.compilePipe(node.Pipe)
	if !ok {
		return false
	}
	c.emit(fastInstr{op: opPushDot, expr: argExpr})
	ok = c.compileInlinedSubTree(sub.Root, &scopeFrame{parent: c.scope, dotAlias: argExpr})
	c.emit(fastInstr{op: opPopDot})
	return ok
}

func unwrapParenPipe(pipe *parse.PipeNode) *parse.PipeNode {
	cur := pipe
	for cur != nil && len(cur.Decl) == 0 && len(cur.Cmds) == 1 && len(cur.Cmds[0].Args) == 1 {
		inner, ok := cur.Cmds[0].Args[0].(*parse.PipeNode)
		if !ok || len(inner.Decl) > 0 {
			break
		}
		cur = inner
	}
	return cur
}

func extractSingleVarPipe(pipe *parse.PipeNode) (string, bool) {
	p := unwrapParenPipe(pipe)
	if p == nil || len(p.Decl) > 0 || len(p.Cmds) != 1 || len(p.Cmds[0].Args) != 1 {
		return "", false
	}
	vn, ok := p.Cmds[0].Args[0].(*parse.VariableNode)
	if !ok || len(vn.Ident) != 1 || vn.Ident[0] == "$" {
		return "", false
	}
	return vn.Ident[0], true
}

func isSimpleDotPipe(pipe *parse.PipeNode) bool {
	p := unwrapParenPipe(pipe)
	if p == nil || len(p.Cmds) != 1 || len(p.Cmds[0].Args) != 1 {
		return false
	}
	_, isDot := p.Cmds[0].Args[0].(*parse.DotNode)
	return isDot
}

type mapKVPair struct {
	key string
	val parse.Node
}

func extractMapKVPairsFromArgs(args []parse.Node) ([]mapKVPair, bool) {
	if len(args) < 3 || (len(args)-1)%2 != 0 {
		return nil, false
	}
	ident, ok := args[0].(*parse.IdentifierNode)
	if !ok || ident.Ident != "mapKV" {
		return nil, false
	}
	pairs := make([]mapKVPair, 0, (len(args)-1)/2)
	for i := 1; i < len(args); i += 2 {
		keyNode, ok := args[i].(*parse.StringNode)
		if !ok {
			return nil, false
		}
		pairs = append(pairs, mapKVPair{
			key: keyNode.Text,
			val: args[i+1],
		})
	}
	return pairs, true
}

func extractMapKVPairs(pipe *parse.PipeNode) ([]mapKVPair, bool) {
	p := unwrapParenPipe(pipe)
	if p == nil || len(p.Decl) > 0 || len(p.Cmds) != 1 {
		return nil, false
	}
	return extractMapKVPairsFromArgs(p.Cmds[0].Args)
}

func extractMapKVPairsFromDecl(declPipe *parse.PipeNode) ([]mapKVPair, bool) {
	if declPipe == nil || len(declPipe.Decl) != 1 || declPipe.IsAssign || len(declPipe.Cmds) != 1 {
		return nil, false
	}
	args := declPipe.Cmds[0].Args
	if len(args) == 1 {
		if inner, ok := args[0].(*parse.PipeNode); ok {
			return extractMapKVPairs(inner)
		}
	}
	return extractMapKVPairsFromArgs(args)
}

func (c *fastCompiler) compileMapKVPairsToSlots(pairs []mapKVPair) (map[string]*fastExpr, bool) {
	overlay := make(map[string]*fastExpr, len(pairs))
	for _, pair := range pairs {
		valExpr, ok := c.compileArg(pair.val)
		if !ok {
			return nil, false
		}
		slot := c.numVars
		c.numVars++
		c.emit(fastInstr{op: opSetVar, slot: slot, expr: valExpr})
		overlay[pair.key] = &fastExpr{kind: exprVar, slot: slot}
	}
	return overlay, true
}

func (c *fastCompiler) tryExtractMapKV(pipe *parse.PipeNode) (map[string]*fastExpr, bool) {
	pairs, ok := extractMapKVPairs(pipe)
	if !ok {
		return nil, false
	}
	return c.compileMapKVPairsToSlots(pairs)
}

// scanVirtualMapKVVars pre-scans a single template tree's AST and returns the
// set of $var names initialized from static-key mapKV calls that can safely be
// virtualized into compile-time VM slot overlays with 0 runtime map allocations.
func scanVirtualMapKVVars(root *parse.ListNode) map[string]bool {
	if root == nil {
		return nil
	}
	declCount := make(map[string]int)
	candidates := make(map[string]bool)
	disqualified := make(map[string]bool)
	abortAll := false

	var scanList func(l *parse.ListNode)
	var scanPipe func(p *parse.PipeNode, declAlreadyHandled bool)
	var scanArg func(n parse.Node)

	recordDecl := func(p *parse.PipeNode) {
		for _, v := range p.Decl {
			if len(v.Ident) == 0 {
				continue
			}
			name := v.Ident[0]
			if p.IsAssign {
				disqualified[name] = true
			} else {
				declCount[name]++
				if declCount[name] > 1 {
					disqualified[name] = true
				}
			}
		}
	}

	scanArg = func(n parse.Node) {
		if n == nil {
			return
		}
		switch a := n.(type) {
		case *parse.VariableNode:
			if len(a.Ident) == 0 {
				return
			}
			// Whole-map access ($v) cannot be virtualized; field access ($v.Key...) can.
			if len(a.Ident) < 2 {
				disqualified[a.Ident[0]] = true
			}
		case *parse.PipeNode:
			scanPipe(a, false)
		}
	}

	scanPipe = func(p *parse.PipeNode, declAlreadyHandled bool) {
		if p == nil {
			return
		}
		if !declAlreadyHandled && len(p.Decl) > 0 {
			recordDecl(p)
		}
		for cmdIdx, cmd := range p.Cmds {
			if cmd == nil || len(cmd.Args) == 0 {
				continue
			}
			isCall := len(cmd.Args) > 1 || cmdIdx > 0
			if isCall {
				if vn, ok := cmd.Args[0].(*parse.VariableNode); ok {
					// Method call on a virtualized mapKV requires at least $v.Key.Method.
					if len(vn.Ident) < 3 {
						disqualified[vn.Ident[0]] = true
					}
				} else {
					scanArg(cmd.Args[0])
				}
				for i := 1; i < len(cmd.Args); i++ {
					scanArg(cmd.Args[i])
				}
			} else {
				scanArg(cmd.Args[0])
			}
		}
	}

	scanList = func(l *parse.ListNode) {
		if l == nil || abortAll {
			return
		}
		for _, rawNode := range l.Nodes {
			switch node := rawNode.(type) {
			case *parse.TextNode, *parse.CommentNode:
			case *parse.ActionNode:
				if node.Pipe == nil {
					continue
				}
				if len(node.Pipe.Decl) > 0 {
					recordDecl(node.Pipe)
					if len(node.Pipe.Decl) == 1 && !node.Pipe.IsAssign {
						varName := node.Pipe.Decl[0].Ident[0]
						if varName != "$" {
							if pairs, ok := extractMapKVPairsFromDecl(node.Pipe); ok {
								candidates[varName] = true
								for _, pair := range pairs {
									scanArg(pair.val)
								}
								continue
							}
						}
					}
					scanPipe(node.Pipe, true)
					continue
				}
				scanPipe(node.Pipe, false)
			case *parse.IfNode:
				scanPipe(node.Pipe, false)
				scanList(node.List)
				scanList(node.ElseList)
			case *parse.RangeNode:
				scanPipe(node.Pipe, false)
				scanList(node.List)
				scanList(node.ElseList)
			case *parse.WithNode:
				scanPipe(node.Pipe, false)
				scanList(node.List)
				scanList(node.ElseList)
			case *parse.TemplateNode:
				if node.Pipe != nil {
					if _, isSingleVar := extractSingleVarPipe(node.Pipe); isSingleVar {
						// Passing $var directly to {{template "partial" $var}} is allowed.
						continue
					}
					scanPipe(node.Pipe, false)
				}
			default:
				abortAll = true
				return
			}
		}
	}

	scanList(root)
	if abortAll || len(candidates) == 0 {
		return nil
	}
	res := make(map[string]bool, len(candidates))
	for name := range candidates {
		if declCount[name] == 1 && !disqualified[name] {
			res[name] = true
		}
	}
	if len(res) == 0 {
		return nil
	}
	return res
}

// compilePipe compiles single- or multi-stage pipelines (a | b | c).
func (c *fastCompiler) compilePipe(pipe *parse.PipeNode) (*fastExpr, bool) {
	if pipe == nil || len(pipe.Cmds) == 0 {
		return nil, false
	}
	prev, ok := c.compileCmd(pipe.Cmds[0], nil)
	if !ok {
		return nil, false
	}
	for i := 1; i < len(pipe.Cmds); i++ {
		prev, ok = c.compileCmd(pipe.Cmds[i], prev)
		if !ok {
			return nil, false
		}
	}
	return prev, true
}

func (c *fastCompiler) compileCmd(cmd *parse.CommandNode, piped *fastExpr) (*fastExpr, bool) {
	if cmd == nil || len(cmd.Args) == 0 {
		return nil, false
	}
	if len(cmd.Args) == 1 && piped == nil {
		if ident, ok := cmd.Args[0].(*parse.IdentifierNode); ok {
			// Zero-arg function call (e.g. {{generateUUID}}).
			return c.compileFuncCall(ident.Ident, nil)
		}
		return c.compileArg(cmd.Args[0])
	}
	ident, ok := cmd.Args[0].(*parse.IdentifierNode)
	if !ok {
		return c.compileMethodCmd(cmd, piped)
	}
	extra := 0
	if piped != nil {
		extra = 1
	}
	args := make([]*fastExpr, len(cmd.Args)-1+extra)
	for i := 1; i < len(cmd.Args); i++ {
		e, ok := c.compileArg(cmd.Args[i])
		if !ok {
			return nil, false
		}
		args[i-1] = e
	}
	if piped != nil {
		args[len(args)-1] = piped
	}
	return c.compileFuncCall(ident.Ident, args)
}

func (c *fastCompiler) compileMethodCmd(cmd *parse.CommandNode, piped *fastExpr) (*fastExpr, bool) {
	var receiver *fastExpr
	var methodName string

	switch head := cmd.Args[0].(type) {
	case *parse.FieldNode:
		if len(head.Ident) == 0 {
			return nil, false
		}
		methodName = head.Ident[len(head.Ident)-1]
		if len(head.Ident) == 1 {
			if c.scope != nil && c.scope.overlay != nil {
				return nil, false
			}
			receiver = &fastExpr{kind: exprDot}
		} else {
			receiver = c.compileField(nil, head.Ident[:len(head.Ident)-1])
		}
	case *parse.VariableNode:
		if len(head.Ident) < 2 {
			return nil, false
		}
		methodName = head.Ident[len(head.Ident)-1]
		if head.Ident[0] == "$" {
			if c.scope != nil && c.scope.rootOverlay != nil {
				if len(head.Ident) < 3 {
					return nil, false
				}
				bound, exists := c.scope.rootOverlay[head.Ident[1]]
				if !exists {
					receiver = &fastExpr{kind: exprNil}
				} else if len(head.Ident) == 3 {
					receiver = bound
				} else {
					receiver = c.compileField(bound, head.Ident[2:len(head.Ident)-1])
				}
			} else if len(head.Ident) == 2 {
				receiver = &fastExpr{kind: exprRoot}
			} else {
				receiver = c.compileField(&fastExpr{kind: exprRoot}, head.Ident[1:len(head.Ident)-1])
			}
		} else if overlay, isVirtual := c.varOverlays[head.Ident[0]]; isVirtual {
			if len(head.Ident) < 3 {
				return nil, false
			}
			bound, exists := overlay[head.Ident[1]]
			if !exists {
				receiver = &fastExpr{kind: exprNil}
			} else if len(head.Ident) == 3 {
				receiver = bound
			} else {
				receiver = c.compileField(bound, head.Ident[2:len(head.Ident)-1])
			}
		} else {
			slot, ok := c.varSlots[head.Ident[0]]
			if !ok {
				return nil, false
			}
			base := &fastExpr{kind: exprVar, slot: slot}
			if len(head.Ident) == 2 {
				receiver = base
			} else {
				receiver = c.compileField(base, head.Ident[1:len(head.Ident)-1])
			}
		}
	default:
		c.fail("unsupported command head")
		return nil, false
	}

	extra := 0
	if piped != nil {
		extra = 1
	}
	args := make([]*fastExpr, len(cmd.Args)-1+extra)
	for i := 1; i < len(cmd.Args); i++ {
		e, ok := c.compileArg(cmd.Args[i])
		if !ok {
			return nil, false
		}
		args[i-1] = e
	}
	if piped != nil {
		args[len(args)-1] = piped
	}
	return &fastExpr{
		kind:       exprMethodCall,
		base:       receiver,
		methodName: methodName,
		args:       args,
	}, true
}

func (c *fastCompiler) compileFuncCall(name string, args []*fastExpr) (*fastExpr, bool) {
	switch name {
	case "call":
		if len(args) < 1 {
			c.fail("call requires at least 1 argument")
			return nil, false
		}
		return &fastExpr{kind: exprCall, args: args}, true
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
	case "date":
		if len(args) != 1 {
			return nil, false
		}
		return &fastExpr{kind: exprDate, args: args}, true
	case "jsTime":
		if len(args) != 1 {
			return nil, false
		}
		return &fastExpr{kind: exprJSTime, args: args}, true
	case "slug":
		if len(args) != 1 {
			return nil, false
		}
		return &fastExpr{kind: exprSlug, args: args}, true
	case "truncate":
		if len(args) != 2 {
			return nil, false
		}
		return &fastExpr{kind: exprTruncate, args: args}, true
	case "generateUUID":
		if len(args) != 0 {
			return nil, false
		}
		return &fastExpr{kind: exprUUID}, true
	case "csrf_token":
		if len(args) != 1 {
			return nil, false
		}
		return &fastExpr{kind: exprCSRFToken, args: args}, true
	default:
		return c.compileCustomFunc(name, args)
	}
}

func (c *fastCompiler) compileCustomFunc(name string, args []*fastExpr) (*fastExpr, bool) {
	fnVal, ok := c.funcMap[name]
	if !ok || fnVal == nil {
		c.fail("unknown function: " + name)
		return nil, false
	}
	rv := reflect.ValueOf(fnVal)
	if rv.Kind() != reflect.Func {
		c.fail("non-func template entry: " + name)
		return nil, false
	}
	ft := rv.Type()
	numOut := ft.NumOut()
	if numOut != 1 && !(numOut == 2 && ft.Out(1).Implements(typeError)) {
		c.fail("unsupported func return signature: " + name)
		return nil, false
	}
	// Functions returning specialized html/template safe types fall back cleanly.
	out0 := ft.Out(0)
	if out0 == typeJS || out0 == typeJSStr || out0 == typeURL || out0 == typeCSS || out0 == typeHTMLAttr || out0 == typeSrcset {
		c.fail("specialized html/template return type: " + name)
		return nil, false
	}
	if ft.IsVariadic() {
		if len(args) < ft.NumIn()-1 {
			return nil, false
		}
	} else if len(args) != ft.NumIn() {
		return nil, false
	}
	return &fastExpr{
		kind:       exprCustomFunc,
		args:       args,
		customFn:   rv,
		fnVariadic: ft.IsVariadic(),
		fnHasErr:   numOut == 2,
	}, true
}

func (c *fastCompiler) compileArg(arg parse.Node) (*fastExpr, bool) {
	switch a := arg.(type) {
	case *parse.DotNode:
		if c.scope != nil && c.scope.overlay != nil {
			return nil, false
		}
		return &fastExpr{kind: exprDot}, true
	case *parse.NilNode:
		return &fastExpr{kind: exprNil}, true
	case *parse.BoolNode:
		return &fastExpr{kind: exprLit, lit: unpackFastVal(a.True), litAny: a.True}, true
	case *parse.StringNode:
		return &fastExpr{kind: exprLit, lit: unpackFastVal(a.Text), litAny: a.Text}, true
	case *parse.NumberNode:
		if a.IsInt {
			return &fastExpr{kind: exprLit, lit: fastIntVal(a.Int64), litAny: int(a.Int64)}, true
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
			if c.scope != nil && c.scope.rootOverlay != nil {
				if len(a.Ident) == 1 {
					return nil, false
				}
				bound, exists := c.scope.rootOverlay[a.Ident[1]]
				if !exists {
					return &fastExpr{kind: exprNil}, true
				}
				if len(a.Ident) == 2 {
					return bound, true
				}
				return c.compileField(bound, a.Ident[2:]), true
			}
			if len(a.Ident) == 1 {
				return &fastExpr{kind: exprRoot}, true
			}
			return c.compileField(&fastExpr{kind: exprRoot}, a.Ident[1:]), true
		}
		if overlay, isVirtual := c.varOverlays[a.Ident[0]]; isVirtual {
			if len(a.Ident) < 2 {
				return nil, false
			}
			bound, exists := overlay[a.Ident[1]]
			if !exists {
				return &fastExpr{kind: exprNil}, true
			}
			if len(a.Ident) == 2 {
				return bound, true
			}
			return c.compileField(bound, a.Ident[2:]), true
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
		return c.compileFuncCall(a.Ident, nil)
	default:
		return nil, false
	}
}

func (c *fastCompiler) compileField(base *fastExpr, ident []string) *fastExpr {
	// If inside an inlined mapKV template, rewrite direct .Key access to the
	// caller expression with zero map allocation. Missing keys evaluate to nil.
	if base == nil && c.scope != nil && c.scope.overlay != nil && len(ident) > 0 {
		bound, ok := c.scope.overlay[ident[0]]
		if !ok {
			return &fastExpr{kind: exprNil}
		}
		if len(ident) == 1 {
			return bound
		}
		steps := make([]fastFieldStep, len(ident)-1)
		for i := 1; i < len(ident); i++ {
			steps[i-1] = fastFieldStep{name: ident[i]}
		}
		return &fastExpr{kind: exprField, base: bound, steps: steps}
	}
	steps := make([]fastFieldStep, len(ident))
	for i, name := range ident {
		steps[i] = fastFieldStep{name: name}
	}
	return &fastExpr{kind: exprField, base: base, steps: steps}
}

// advanceHTMLCtx tracks HTML and script-string lexical context over static text
// chunks so the compiler picks the right escaper or falls back safely.
func advanceHTMLCtx(ctx htmlCtx, s string, tagBuf, attrBuf *string, attrStart *bool, attrJSStr *byte, attrJSEsc, jsEsc *bool) htmlCtx {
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
			*attrStart = false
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
				switch *tagBuf {
				case "script":
					*jsEsc = false
					ctx = ctxScript
				case "style":
					ctx = ctxStyle
				default:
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
				switch *tagBuf {
				case "script":
					*jsEsc = false
					ctx = ctxScript
				case "style":
					ctx = ctxStyle
				default:
					ctx = ctxText
				}
			case ' ', '\t', '\n', '\r', '/':
				*attrBuf = ""
			case '=':
				for i < len(s) && (s[i] == ' ' || s[i] == '\t' || s[i] == '\n' || s[i] == '\r') {
					i++
				}
				if i < len(s) {
					switch s[i] {
					case '"':
						i++
						*attrStart = true
						*attrJSStr = 0
						*attrJSEsc = false
						ctx = ctxAttrDouble
					case '\'':
						i++
						*attrStart = true
						*attrJSStr = 0
						*attrJSEsc = false
						ctx = ctxAttrSingle
					}
				}
			default:
				*attrBuf += string(ch)
			}

		case ctxAttrDouble:
			isEv := isEventAttr(strings.ToLower(*attrBuf))
			for i < len(s) {
				ch := s[i]
				i++
				if ch == '"' {
					*attrBuf = ""
					*attrStart = false
					*attrJSStr = 0
					*attrJSEsc = false
					ctx = ctxAttrUnquoted
					break
				}
				*attrStart = false
				if isEv {
					if *attrJSStr != 0 {
						if *attrJSEsc {
							*attrJSEsc = false
						} else if ch == '\\' {
							*attrJSEsc = true
						} else if ch == *attrJSStr {
							*attrJSStr = 0
						}
					} else if ch == '\'' {
						*attrJSStr = '\''
					}
				}
			}

		case ctxAttrSingle:
			isEv := isEventAttr(strings.ToLower(*attrBuf))
			for i < len(s) {
				ch := s[i]
				i++
				if ch == '\'' {
					*attrBuf = ""
					*attrStart = false
					*attrJSStr = 0
					*attrJSEsc = false
					ctx = ctxAttrUnquoted
					break
				}
				*attrStart = false
				if isEv {
					if *attrJSStr != 0 {
						if *attrJSEsc {
							*attrJSEsc = false
						} else if ch == '\\' {
							*attrJSEsc = true
						} else if ch == *attrJSStr {
							*attrJSStr = 0
						}
					} else if ch == '"' {
						*attrJSStr = '"'
					}
				}
			}

		case ctxScript:
			ch := s[i]
			if ch == '<' && i+8 <= len(s) && strings.EqualFold(s[i:i+8], "</script") {
				end := strings.IndexByte(s[i:], '>')
				if end < 0 {
					return ctxUnsafe
				}
				i += end + 1
				*tagBuf = ""
				ctx = ctxText
				continue
			}
			if ch == '/' && i+1 < len(s) {
				if s[i+1] == '/' {
					i += 2
					ctx = ctxScriptLineComment
					continue
				}
				if s[i+1] == '*' {
					i += 2
					ctx = ctxScriptBlockComment
					continue
				}
			}
			if ch == '"' {
				i++
				*jsEsc = false
				ctx = ctxScriptStrDouble
				continue
			}
			if ch == '\'' {
				i++
				*jsEsc = false
				ctx = ctxScriptStrSingle
				continue
			}
			i++

		case ctxScriptStrDouble:
			for i < len(s) {
				ch := s[i]
				i++
				if *jsEsc {
					*jsEsc = false
					continue
				}
				if ch == '\\' {
					*jsEsc = true
					continue
				}
				if ch == '"' {
					ctx = ctxScript
					break
				}
			}

		case ctxScriptStrSingle:
			for i < len(s) {
				ch := s[i]
				i++
				if *jsEsc {
					*jsEsc = false
					continue
				}
				if ch == '\\' {
					*jsEsc = true
					continue
				}
				if ch == '\'' {
					ctx = ctxScript
					break
				}
			}

		case ctxScriptLineComment:
			idx := strings.IndexByte(s[i:], '\n')
			if idx < 0 {
				return ctxScriptLineComment
			}
			i += idx + 1
			ctx = ctxScript

		case ctxScriptBlockComment:
			idx := strings.Index(s[i:], "*/")
			if idx < 0 {
				return ctxScriptBlockComment
			}
			i += idx + 2
			ctx = ctxScript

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
	return ft.exec(vm, rootData)
}

// renderWithGlobals executes the compiled bytecode with registered global
// BeforeRenderHtml hooks populated into vm's pooled slices.
// The caller must call releaseRenderGlobals(hooks, vm.pooledGlobals) and releaseFastVM(vm).
func (ft *fastTemplate) renderWithGlobals(rootData any, c *Context, hooks []globalRenderHook) *fastVMState {
	vm := acquireFastVM(ft.numVars)
	acquireRenderGlobals(c, hooks, &vm.globals, &vm.pooledGlobals)
	return ft.exec(vm, rootData)
}

func (ft *fastTemplate) exec(vm *fastVMState, rootData any) *fastVMState {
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
			if inst.mode == emitHTML && inst.expr.kind == exprField && inst.expr.base == nil && len(inst.expr.steps) == 1 {
				step := &inst.expr.steps[0]
				if ce := step.ic.Load(); ce != nil {
					var basePtr unsafe.Pointer
					if ce.globalSlot == 0 {
						if dot.ft != nil && dot.ft.kind == reflect.Struct && dot.ptr != nil && !dot.ft.direct && ce.owner == dot.ft {
							basePtr = dot.ptr
						}
					} else if len(vm.dots) == 1 && (dot.ft == nil || (dot.ft.kind == reflect.Struct && !dot.ft.direct)) && ce.missOwner == dot.ft {
						gi := ce.globalSlot - 1
						if gi < len(vm.globals) && vm.globals[gi].ft == ce.owner && vm.globals[gi].ptr != nil {
							basePtr = vm.globals[gi].ptr
						}
					}
					if basePtr != nil {
						fp := unsafe.Add(basePtr, ce.offset)
						if !ce.ft.direct && !ce.ft.isStringer {
							switch ce.ft.kind {
							case reflect.String:
								if ce.ft.isTemplateHTML {
									buf = append(buf, (*(*string)(fp))...)
								} else {
									buf = appendEscapedHTML(buf, *(*string)(fp))
								}
								continue
							case reflect.Int:
								buf = strconv.AppendInt(buf, int64(*(*int)(fp)), 10)
								continue
							case reflect.Int64:
								buf = strconv.AppendInt(buf, *(*int64)(fp), 10)
								continue
							}
						}
					}
				}
			}
			val := evalExpr(inst.expr, root, dot, vm)
			switch inst.mode {
			case emitHTML:
				buf = appendFastVal(buf, val, true)
			case emitRaw:
				buf = appendFastVal(buf, val, false)
			case emitURLStart:
				buf = appendEscapedURLAttr(buf, valAsString(val), true)
			case emitURL:
				buf = appendEscapedURLAttr(buf, valAsString(val), false)
			case emitJSString:
				buf = appendEscapedJSString(buf, valAsString(val))
			case emitJSAttrString:
				buf = appendEscapedJSAttrString(buf, valAsString(val))
			}

		case opSetVar:
			dot := vm.dots[len(vm.dots)-1]
			vm.vars[inst.slot] = evalExpr(inst.expr, root, dot, vm)

		case opJump:
			pc = inst.target - 1

		case opJumpIfFalse:
			dot := vm.dots[len(vm.dots)-1]
			if !evalExpr(inst.expr, root, dot, vm).isTruthy() {
				pc = inst.target - 1
			}

		case opPushDot:
			dot := vm.dots[len(vm.dots)-1]
			vm.dots = append(vm.dots, evalExpr(inst.expr, root, dot, vm))

		case opPopDot:
			vm.dots = vm.dots[:len(vm.dots)-1]

		case opRangeBegin:
			dot := vm.dots[len(vm.dots)-1]
			val := evalExpr(inst.expr, root, dot, vm)
			loop, key, elem, ok := startFastLoop(val, inst.keySlot, inst.valSlot)
			if !ok {
				pc = inst.target - 1
				continue
			}
			vm.loops = append(vm.loops, loop)
			vm.dots = append(vm.dots, elem)
			if loop.keySlot >= 0 {
				vm.vars[loop.keySlot] = key
			}
			if loop.valSlot >= 0 {
				vm.vars[loop.valSlot] = elem
			}

		case opRangeNext:
			l := &vm.loops[len(vm.loops)-1]
			l.idx++
			if l.idx >= l.count {
				vm.loops = vm.loops[:len(vm.loops)-1]
				vm.dots = vm.dots[:len(vm.dots)-1]
				continue
			}
			key, elem := nextFastLoopElem(l)
			vm.dots[len(vm.dots)-1] = elem
			if l.keySlot >= 0 {
				vm.vars[l.keySlot] = key
			}
			if l.valSlot >= 0 {
				vm.vars[l.valSlot] = elem
			}
			pc = inst.target - 1
		}
	}

	vm.buf = buf
	return vm
}

func startFastLoop(val fastVal, keySlot, valSlot int) (fastLoop, fastVal, fastVal, bool) {
	if val.ft == nil {
		return fastLoop{}, fastVal{}, fastVal{}, false
	}

	// Fast path: direct slice memory iteration (zero alloc, zero reflect).
	if val.ft.kind == reflect.Slice && val.ptr != nil && !val.ft.direct && val.ft.elem != nil {
		sh := (*fastSliceHeader)(val.ptr)
		if sh.len == 0 {
			return fastLoop{}, fastVal{}, fastVal{}, false
		}
		l := fastLoop{
			val:     val,
			idx:     0,
			count:   sh.len,
			keySlot: keySlot,
			valSlot: valSlot,
			isSlice: true,
			data:    sh.data,
			elemFT:  val.ft.elem,
		}
		return l, fastIntVal(0), sliceElemAt(l.data, 0, l.elemFT), true
	}

	// Cold path: maps, arrays, channels, or non-addressable slices.
	v := val.toAny()
	if v == nil {
		return fastLoop{}, fastVal{}, fastVal{}, false
	}
	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Slice, reflect.Array:
		n := rv.Len()
		if n == 0 {
			return fastLoop{}, fastVal{}, fastVal{}, false
		}
		l := fastLoop{val: val, idx: 0, count: n, keySlot: keySlot, valSlot: valSlot, rv: rv}
		return l, fastIntVal(0), unpackFastVal(rv.Index(0).Interface()), true
	case reflect.Map:
		keys := rv.MapKeys()
		if len(keys) == 0 {
			return fastLoop{}, fastVal{}, fastVal{}, false
		}
		l := fastLoop{val: val, idx: 0, count: len(keys), keySlot: keySlot, valSlot: valSlot, rv: rv, mapKeys: keys, isMap: true}
		return l, unpackFastVal(keys[0].Interface()), unpackFastVal(rv.MapIndex(keys[0]).Interface()), true
	default:
		return fastLoop{}, fastVal{}, fastVal{}, false
	}
}

func nextFastLoopElem(l *fastLoop) (fastVal, fastVal) {
	if l.isSlice {
		return fastIntVal(int64(l.idx)), sliceElemAt(l.data, l.idx, l.elemFT)
	}
	if l.isMap {
		k := l.mapKeys[l.idx]
		return unpackFastVal(k.Interface()), unpackFastVal(l.rv.MapIndex(k).Interface())
	}
	return fastIntVal(int64(l.idx)), unpackFastVal(l.rv.Index(l.idx).Interface())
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

func evalExpr(e *fastExpr, root, dot fastVal, vm *fastVMState) fastVal {
	switch e.kind {
	case exprNil:
		return fastVal{}
	case exprDot:
		return dot
	case exprRoot:
		return root
	case exprVar:
		return vm.vars[e.slot]
	case exprLit:
		return e.lit
	case exprField:
		isRootLookup := false
		cur := dot
		if e.base == nil {
			isRootLookup = len(vm.dots) == 1
		} else {
			isRootLookup = e.base.kind == exprRoot
			cur = evalExpr(e.base, root, dot, vm)
		}
		for i := range e.steps {
			step := &e.steps[i]
			var ok bool
			if i == 0 && isRootLookup && len(vm.globals) > 0 {
				cur, ok = lookupRootField(cur, vm.globals, step.name, &step.ic)
			} else {
				cur, ok = cur.lookupField(step.name, &step.ic)
			}
			if !ok {
				return fastVal{}
			}
		}
		return cur
	case exprLen:
		n, _ := evalExpr(e.args[0], root, dot, vm).fastLen()
		return fastIntVal(int64(n))
	case exprNot:
		b := !evalExpr(e.args[0], root, dot, vm).isTruthy()
		return unpackFastVal(b)
	case exprAnd:
		var last fastVal
		for _, a := range e.args {
			last = evalExpr(a, root, dot, vm)
			if !last.isTruthy() {
				return last
			}
		}
		return last
	case exprOr:
		var last fastVal
		for _, a := range e.args {
			last = evalExpr(a, root, dot, vm)
			if last.isTruthy() {
				return last
			}
		}
		return last
	case exprEq:
		first := evalExpr(e.args[0], root, dot, vm)
		for _, a := range e.args[1:] {
			if evalEqual(first, evalExpr(a, root, dot, vm)) {
				return unpackFastVal(true)
			}
		}
		return unpackFastVal(false)
	case exprNe:
		return unpackFastVal(!evalEqual(evalExpr(e.args[0], root, dot, vm), evalExpr(e.args[1], root, dot, vm)))
	case exprLt:
		c, ok := evalCompare(evalExpr(e.args[0], root, dot, vm), evalExpr(e.args[1], root, dot, vm))
		return unpackFastVal(ok && c < 0)
	case exprGt:
		c, ok := evalCompare(evalExpr(e.args[0], root, dot, vm), evalExpr(e.args[1], root, dot, vm))
		return unpackFastVal(ok && c > 0)
	case exprLe:
		c, ok := evalCompare(evalExpr(e.args[0], root, dot, vm), evalExpr(e.args[1], root, dot, vm))
		return unpackFastVal(ok && c <= 0)
	case exprGe:
		c, ok := evalCompare(evalExpr(e.args[0], root, dot, vm), evalExpr(e.args[1], root, dot, vm))
		return unpackFastVal(ok && c >= 0)
	case exprIndex:
		cur := evalExpr(e.args[0], root, dot, vm)
		for _, keyExpr := range e.args[1:] {
			cur = evalIndex(cur, evalExpr(keyExpr, root, dot, vm))
		}
		return cur
	case exprSafe:
		v := evalExpr(e.args[0], root, dot, vm)
		if v.ft != nil && v.ft.kind == reflect.String && v.ptr != nil && !v.ft.direct {
			return unpackFastVal(template.HTML(*(*string)(v.ptr)))
		}
		if s, ok := v.toAny().(string); ok {
			return unpackFastVal(template.HTML(s))
		}
		return v
	case exprJSON:
		v := evalExpr(e.args[0], root, dot, vm).toAny()
		d, err := json.MarshalIndent(v, "", "\t")
		if err != nil {
			return unpackFastVal("cannot marshal data")
		}
		return unpackFastVal(string(d))
	case exprContains:
		s := strings.ToLower(valAsString(evalExpr(e.args[0], root, dot, vm)))
		for _, a := range e.args[1:] {
			if strings.Contains(s, valAsString(evalExpr(a, root, dot, vm))) {
				return unpackFastVal(true)
			}
		}
		return unpackFastVal(false)
	case exprStartWith:
		s := strings.ToLower(valAsString(evalExpr(e.args[0], root, dot, vm)))
		for _, a := range e.args[1:] {
			if strings.HasPrefix(s, valAsString(evalExpr(a, root, dot, vm))) {
				return unpackFastVal(true)
			}
		}
		return unpackFastVal(false)
	case exprFinishWith:
		s := strings.ToLower(valAsString(evalExpr(e.args[0], root, dot, vm)))
		for _, a := range e.args[1:] {
			if strings.HasSuffix(s, valAsString(evalExpr(a, root, dot, vm))) {
				return unpackFastVal(true)
			}
		}
		return unpackFastVal(false)
	case exprAdd:
		a, okA := valAsInt64(evalExpr(e.args[0], root, dot, vm))
		b, okB := valAsInt64(evalExpr(e.args[1], root, dot, vm))
		if okA && okB {
			return fastIntVal(a + b)
		}
		return fastVal{}
	case exprPrintf:
		fmtStr := valAsString(evalExpr(e.args[0], root, dot, vm))
		fargs := make([]any, len(e.args)-1)
		for i := 1; i < len(e.args); i++ {
			fargs[i-1] = evalExpr(e.args[i], root, dot, vm).toAny()
		}
		return unpackFastVal(fmt.Sprintf(fmtStr, fargs...))
	case exprPrint:
		fargs := make([]any, len(e.args))
		for i := range e.args {
			fargs[i] = evalExpr(e.args[i], root, dot, vm).toAny()
		}
		return unpackFastVal(fmt.Sprint(fargs...))
	case exprDate:
		fn := functions["date"].(func(any) string)
		return unpackFastVal(fn(evalExpr(e.args[0], root, dot, vm).toAny()))
	case exprJSTime:
		fn := functions["jsTime"].(func(any) string)
		return unpackFastVal(fn(evalExpr(e.args[0], root, dot, vm).toAny()))
	case exprSlug:
		s := valAsString(evalExpr(e.args[0], root, dot, vm))
		if len(s) == 0 {
			return unpackFastVal("")
		}
		res, err := ToSlug(s)
		if err != nil {
			return unpackFastVal("")
		}
		return unpackFastVal(res)
	case exprTruncate:
		v := evalExpr(e.args[0], root, dot, vm).toAny()
		sz, ok := valAsInt64(evalExpr(e.args[1], root, dot, vm))
		if !ok {
			return unpackFastVal(v)
		}
		if s, isStr := v.(string); isStr && len(s) > int(sz) {
			return unpackFastVal(s[:int(sz)] + "...")
		}
		return unpackFastVal(v)
	case exprUUID:
		uuid, _ := GenerateUUID()
		return unpackFastVal(template.HTML(uuid))
	case exprCSRFToken:
		req, _ := evalExpr(e.args[0], root, dot, vm).toAny().(*http.Request)
		if req != nil {
			if csrf, _ := req.Cookie("csrf_token"); csrf != nil {
				return unpackFastVal(template.HTML(fmt.Sprintf("   <input type=\"hidden\" id=\"csrf_token\" value=\"%s\">   ", csrf.Value)))
			}
		}
		return unpackFastVal(template.HTML(""))
	case exprCustomFunc:
		return invokeReflectFunc(e.customFn, e.args, root, dot, vm)
	case exprCall:
		fnVal := evalExpr(e.args[0], root, dot, vm).toAny()
		if fnVal == nil {
			return fastVal{}
		}
		rv := reflect.ValueOf(fnVal)
		if rv.Kind() != reflect.Func {
			return fastVal{}
		}
		return invokeReflectFunc(rv, e.args[1:], root, dot, vm)
	case exprMethodCall:
		rcv := evalExpr(e.base, root, dot, vm).toAny()
		if rcv == nil {
			return fastVal{}
		}
		// Zero-reflection fast path for time.Time.Format(layout).
		if e.methodName == "Format" && len(e.args) == 1 {
			if tm, ok := rcv.(time.Time); ok {
				return unpackFastVal(tm.Format(valAsString(evalExpr(e.args[0], root, dot, vm))))
			}
			if tm, ok := rcv.(*time.Time); ok && tm != nil {
				return unpackFastVal(tm.Format(valAsString(evalExpr(e.args[0], root, dot, vm))))
			}
		}
		rv := reflect.ValueOf(rcv)
		m := rv.MethodByName(e.methodName)
		if !m.IsValid() {
			return fastVal{}
		}
		return invokeReflectFunc(m, e.args, root, dot, vm)
	default:
		return fastVal{}
	}
}

func invokeReflectFunc(fn reflect.Value, argExprs []*fastExpr, root, dot fastVal, vm *fastVMState) fastVal {
	ft := fn.Type()
	numOut := ft.NumOut()
	if numOut != 1 && !(numOut == 2 && ft.Out(1).Implements(typeError)) {
		return fastVal{}
	}
	variadic := ft.IsVariadic()
	if variadic {
		if len(argExprs) < ft.NumIn()-1 {
			return fastVal{}
		}
	} else if len(argExprs) != ft.NumIn() {
		return fastVal{}
	}
	in := make([]reflect.Value, len(argExprs))
	for i, arg := range argExprs {
		v := evalExpr(arg, root, dot, vm).toAny()
		var expectedType reflect.Type
		if variadic && i >= ft.NumIn()-1 {
			expectedType = ft.In(ft.NumIn() - 1).Elem()
		} else {
			expectedType = ft.In(i)
		}
		if v == nil {
			in[i] = reflect.Zero(expectedType)
			continue
		}
		rv := reflect.ValueOf(v)
		if rv.Type().AssignableTo(expectedType) {
			in[i] = rv
		} else if rv.Type().ConvertibleTo(expectedType) {
			in[i] = rv.Convert(expectedType)
		} else {
			return fastVal{}
		}
	}
	out := fn.Call(in)
	if numOut == 2 && !out[1].IsNil() {
		return fastVal{}
	}
	return unpackFastVal(out[0].Interface())
}

func valAsString(fv fastVal) string {
	if fv.isInt {
		var buf [20]byte
		i := len(buf)
		n := fv.intVal
		neg := n < 0
		if neg {
			n = -n
		}
		for {
			i--
			buf[i] = byte('0' + n%10)
			n /= 10
			if n == 0 {
				break
			}
		}
		if neg {
			i--
			buf[i] = '-'
		}
		return string(buf[i:])
	}
	if fv.ft != nil && fv.ft.kind == reflect.String && fv.ptr != nil && !fv.ft.direct {
		return *(*string)(fv.ptr)
	}
	if s, ok := fv.toAny().(string); ok {
		return s
	}
	return fmt.Sprint(fv.toAny())
}

func valAsInt64(fv fastVal) (int64, bool) {
	if fv.isInt {
		return fv.intVal, true
	}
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
	if a.isInt && b.isInt {
		return a.intVal == b.intVal
	}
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
