package ksmux

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"html/template"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
	"unsafe"

	"github.com/kamalshkeir/ksmux/ws"
	"github.com/kamalshkeir/kstrct"
	"github.com/kamalshkeir/lg"
)

var contextPool sync.Pool

const maxHTMLBufCap = 64 << 10

var htmlBufPool = sync.Pool{
	New: func() any {
		return bytes.NewBuffer(make([]byte, 0, 2048))
	},
}

var (
	htmlContentTypeHeader = []string{"text/html; charset=utf-8"}
	jsonContentTypeHeader = []string{"application/json"}
)

type ContextKey string

func init() {
	contextPool.New = func() interface{} {
		return &Context{
			status: 200,
			Params: Params{},
		}
	}
}

type Context struct {
	http.ResponseWriter
	*http.Request
	Params      Params
	status      int
	pushOptions *http.PushOptions
}

func (c *Context) Param(name string) string {
	return c.Params.ByName(name)
}

// Stream send SSE Streaming Response
func (c *Context) Stream(response string) error {
	defer c.Flush()
	_, err := c.ResponseWriter.Write([]byte("data: " + response + "\n\n"))
	if lg.CheckError(err) {
		return err
	}
	return nil
}

func (c *Context) WithPushOptions(opts *http.PushOptions) {
	c.pushOptions = opts
}

func (c *Context) UpgradeConnection() (*ws.Conn, error) {
	return ws.UpgradeConnection(c.ResponseWriter, c.Request, nil)
}

func (c *Context) SliceParams() Params {
	return c.Params
}

func (c *Context) reset() {
	c.Params = c.Params[:0]
	c.status = 200
	c.Request = nil
	c.ResponseWriter = nil
	c.pushOptions = nil
}

// Context return request context
func (c *Context) Context() context.Context {
	return c.Request.Context()
}

type EarlyHintType string

var (
	EarlyHint_OBJECT   EarlyHintType = "object"
	EarlyHint_IMAGE    EarlyHintType = "image"
	EarlyHint_AUDIO    EarlyHintType = "audio"
	EarlyHint_TRACK    EarlyHintType = "track"
	EarlyHint_VIDEO    EarlyHintType = "video"
	EarlyHint_DOCUMENT EarlyHintType = "document"
	EarlyHint_EMBED    EarlyHintType = "embed"
	EarlyHint_STYLE    EarlyHintType = "style"
	EarlyHint_SCRIPT   EarlyHintType = "script"
	EarlyHint_FETCH    EarlyHintType = "fetch"
	EarlyHint_FONT     EarlyHintType = "font"
	EarlyHint_WORKER   EarlyHintType = "worker"
)

type EarlyHint struct {
	Type EarlyHintType
	URL  string
	Rel  string
}

func (c *Context) EarlyHint(hints ...EarlyHint) {
	for _, hint := range hints {
		c.AddHeader("Early-Data", "<"+hint.URL+">; rel="+hint.Rel+"; as="+string(hint.Type))
	}
	if len(hints) > 0 {
		c.SetStatus(http.StatusEarlyHints)
	}
}

// Status set status to context, will not be writed to header
func (c *Context) Status(code int) *Context {
	c.status = code
	return c
}

// Text return text with custom code to the client
func (c *Context) Text(body string) {
	if c.status == 0 {
		c.status = 200
	}
	c.SetStatus(c.status)
	_, err := c.ResponseWriter.Write([]byte(body))
	lg.CheckError(err)
}

func isSecureRequest(r *http.Request) bool {
	if COOKIES_SECURE {
		return true
	}
	if r == nil {
		return false
	}
	if r.TLS != nil {
		return true
	}
	if proto := r.Header.Get("X-Forwarded-Proto"); proto != "" {
		if idx := strings.IndexByte(proto, ','); idx != -1 {
			proto = proto[:idx]
		}
		if strings.EqualFold(strings.TrimSpace(proto), "https") {
			return true
		}
	}
	return false
}

// SetCookie set cookie given key and value
func (c *Context) SetCookie(key, value string, maxAge ...time.Duration) {
	secure := isSecureRequest(c.Request)
	sameSite := COOKIES_SameSite
	if firstRouter != nil && firstRouter.state.corsEnabled.Load() && secure {
		sameSite = http.SameSiteNoneMode
	}
	var ma int
	if len(maxAge) > 0 {
		ma = int(maxAge[0].Seconds())
		http.SetCookie(c.ResponseWriter, &http.Cookie{
			Name:     key,
			Value:    value,
			Path:     "/",
			Expires:  time.Now().Add(maxAge[0]),
			HttpOnly: COOKIES_HttpOnly,
			SameSite: sameSite,
			Secure:   secure,
			MaxAge:   ma,
		})
	} else {
		ma = int(COOKIES_Expires.Seconds())
		http.SetCookie(c.ResponseWriter, &http.Cookie{
			Name:     key,
			Value:    value,
			Path:     "/",
			Expires:  time.Now().Add(COOKIES_Expires),
			HttpOnly: COOKIES_HttpOnly,
			SameSite: sameSite,
			Secure:   secure,
			MaxAge:   ma,
		})
	}
}

// GetCookie get cookie with specific key
func (c *Context) GetCookie(key string) (string, error) {
	v, err := c.Request.Cookie(key)
	if err != nil {
		return "", err
	}
	return v.Value, nil
}

// DeleteCookie delete cookie with specific key
func (c *Context) DeleteCookie(key string) {
	secure := isSecureRequest(c.Request)
	sameSite := COOKIES_SameSite
	if firstRouter != nil && firstRouter.state.corsEnabled.Load() && secure {
		sameSite = http.SameSiteNoneMode
	}
	http.SetCookie(c.ResponseWriter, &http.Cookie{
		Name:     key,
		Value:    "",
		Path:     "/",
		Expires:  time.Unix(0, 0),
		HttpOnly: COOKIES_HttpOnly,
		SameSite: sameSite,
		Secure:   secure,
		MaxAge:   -1,
	})
}

func (c *Context) MatchedPath() string {
	return c.Params.ByName(MatchedRoutePathParam)
}

// AddHeader Add append a header value to key if exist
func (c *Context) AddHeader(key, value string) {
	c.ResponseWriter.Header().Add(key, value)
}

// SetHeader Set the header value to the new value, old removed
func (c *Context) SetHeader(key, value string) {
	c.ResponseWriter.Header().Set(key, value)
}

// SetHeader Set the header value to the new value, old removed
func (c *Context) SetStatus(statusCode int) {
	c.status = statusCode
	c.ResponseWriter.WriteHeader(statusCode)
}

// QueryParam get query param
func (c *Context) QueryParam(name string) string {
	return c.Request.URL.Query().Get(name)
}

// Json return json to the client with zero-alloc buffer pooling and
// precomputed Content-Length headers, avoiding interface boxing for slices and
// value structs via Go 1.27 generic methods.
func (c *Context) Json[T any](data T) {
	if ptrPlan, _ := lookupJSONPlan((*T)(nil)); ptrPlan != nil && ptrPlan.elemPlan != nil && ptrPlan.elemPlan.pureReady {
		c.writePureJSON(ptrPlan.elemPlan, unsafe.Pointer(&data))
		return
	}
	c.jsonAny(any(data))
}

func (c *Context) writePureJSON(plan *jsonTypePlan, ptr unsafe.Pointer) {
	jb := acquireJSONBuf()
	buf, err := encodePurePlan(jb.buf, plan, ptr, 0)
	if err != nil {
		jb.buf = buf
		releaseJSONBuf(jb)
		c.writeJSONError(err)
		return
	}
	buf = append(buf, '\n')
	c.writeJSONResponse(buf)
	jb.buf = buf
	releaseJSONBuf(jb)
}

func (c *Context) jsonAny(data any) {
	jb := acquireJSONBuf()
	buf, err := appendJSONDepth(jb.buf, data, 0)
	if err != nil {
		jb.buf = buf
		releaseJSONBuf(jb)
		c.writeJSONError(err)
		return
	}
	buf = append(buf, '\n')
	c.writeJSONResponse(buf)
	jb.buf = buf
	releaseJSONBuf(jb)
}

// JsonIndent return json indented to the client
func (c *Context) JsonIndent(data any) {
	by, err := json.MarshalIndent(data, "", " \t")
	if lg.CheckError(err) {
		c.ResponseWriter.Header()["Content-Type"] = jsonContentTypeHeader
		if c.status == 0 {
			c.status = http.StatusOK
		}
		c.SetStatus(c.status)
		return
	}
	c.writeJSONResponse(by)
}

func (c *Context) writeJSONResponse(buf []byte) {
	h := c.ResponseWriter.Header()
	h["Content-Type"] = jsonContentTypeHeader
	if len(h["Content-Encoding"]) == 0 {
		setContentLengthHeader(h, len(buf))
	}
	if c.status == 0 {
		c.status = http.StatusOK
	}
	c.SetStatus(c.status)

	_, err := c.ResponseWriter.Write(buf)
	lg.CheckError(err)
}

func (c *Context) writeJSONError(err error) {
	c.ResponseWriter.Header()["Content-Type"] = jsonContentTypeHeader
	if c.status == 0 {
		c.status = http.StatusOK
	}
	c.SetStatus(c.status)
	lg.CheckError(err)
}

func (c *Context) writeHTMLResponse(buf []byte) {
	h := c.ResponseWriter.Header()
	h["Content-Type"] = htmlContentTypeHeader
	if len(h["Content-Encoding"]) == 0 {
		setContentLengthHeader(h, len(buf))
	}
	if c.status == 0 {
		c.status = http.StatusOK
	}
	c.SetStatus(c.status)

	_, err := c.ResponseWriter.Write(buf)
	lg.CheckError(err)
}

// Html renders template_name directly from data (prefer a typed struct pointer
// or nil for zero-map, inline-cached lookups). Any registered BeforeRenderHtml
// hooks are pooled, populated, and exposed as top-level fields in the fast
// bytecode engine. It does not mutate data or inject "Request"; include
// Request *http.Request in a BeforeRenderHtml hook struct if templates need it.
func (c *Context) Html(template_name string, data any) {
	hooksPtr := globalRenderHooks.Load()

	if ft, ok := cachedFastTemplates.Get(template_name); ok {
		if hooksPtr == nil || len(*hooksPtr) == 0 {
			vm := ft.render(data)
			c.writeHTMLResponse(vm.buf)
			releaseFastVM(vm)
			return
		}
		hooks := *hooksPtr
		vm := ft.renderWithGlobals(data, c, hooks)
		c.writeHTMLResponse(vm.buf)
		releaseRenderGlobals(hooks, vm.pooledGlobals)
		releaseFastVM(vm)
		return
	}

	tmpl, ok := cachedTemplates.Get(template_name)
	if !ok {
		c.status = http.StatusInternalServerError
		lg.Error("template not found in cache", "template", template_name)
		http.Error(c.ResponseWriter, fmt.Sprintf("template %s not found", template_name), c.status)
		return
	}

	buff := htmlBufPool.Get().(*bytes.Buffer)
	buff.Reset()

	execData := data
	var (
		hooks   []globalRenderHook
		globals []fastVal
		pooled  []any
	)
	if hooksPtr != nil && len(*hooksPtr) > 0 {
		hooks = *hooksPtr
		acquireRenderGlobals(c, hooks, &globals, &pooled)
		execData = mergeRenderData(data, globals)
	}

	err := tmpl.Execute(buff, execData)
	if len(pooled) > 0 {
		releaseRenderGlobals(hooks, pooled)
	}
	if lg.CheckError(err) {
		if buff.Cap() <= maxHTMLBufCap {
			buff.Reset()
			htmlBufPool.Put(buff)
		}
		c.status = http.StatusInternalServerError
		lg.Error("could not render", "err", err, "temp", template_name)
		http.Error(c.ResponseWriter, fmt.Sprintf("could not render %s : %v", template_name, err), c.status)
		return
	}

	c.writeHTMLResponse(buff.Bytes())
	if buff.Cap() <= maxHTMLBufCap {
		buff.Reset()
		htmlBufPool.Put(buff)
	}
}

// SaveRawHtml save templateRaw as templateName to be able to use it like c.RawHtml
func SaveRawHtml(templateRaw string, templateName string) {
	t, err := template.New("raw").Funcs(functions).Parse(templateRaw)
	if !lg.CheckError(err) {
		rawTemplates.Set(templateName, t)
	}
}

func ExecuteRawHtml(rawTemplateName string, data map[string]any) (string, error) {
	var buff bytes.Buffer
	if data == nil {
		data = make(map[string]any)
	}
	t, ok := rawTemplates.Get(rawTemplateName)
	if !ok {
		return "", fmt.Errorf("template not registered. Use ksmux.SaveRawHtml before using c.RawHtml")
	}
	if err := t.Execute(&buff, data); lg.CheckError(err) {
		return "", err
	}
	return buff.String(), nil
}

// NamedRawHtml render rawTemplateName with data using go engine, make sure to save the html using ksmux.SaveRawHtml outside the handler
func (c *Context) NamedRawHtml(rawTemplateName string, data map[string]any) error {
	var buff bytes.Buffer
	if data == nil {
		data = make(map[string]any)
	}
	data["Request"] = c.Request
	t, ok := rawTemplates.Get(rawTemplateName)
	if !ok {
		return fmt.Errorf("template not registered. Use ksmux.SaveRawHtml before using c.RawHtml")
	}

	var execData any = data
	var (
		hooks   []globalRenderHook
		globals []fastVal
		pooled  []any
	)
	if hooksPtr := globalRenderHooks.Load(); hooksPtr != nil && len(*hooksPtr) > 0 {
		hooks = *hooksPtr
		acquireRenderGlobals(c, hooks, &globals, &pooled)
		execData = mergeRenderData(data, globals)
	}

	err := t.Execute(&buff, execData)
	if len(pooled) > 0 {
		releaseRenderGlobals(hooks, pooled)
	}
	if lg.CheckError(err) {
		return err
	}
	c.SetHeader("Content-Type", "text/html; charset=utf-8")
	if c.status == 0 {
		c.status = 200
	}
	c.SetStatus(c.status)
	_, err = buff.WriteTo(c.ResponseWriter)
	if lg.CheckError(err) {
		return err
	}
	return nil
}

// RawHtml renders rawTemplate with data using the Go html/template engine.
func (c *Context) RawHtml(rawTemplate string, data map[string]any) error {
	var buff bytes.Buffer
	if data == nil {
		data = make(map[string]any)
	}
	data["Request"] = c.Request
	t, err := template.New("rawww").Funcs(functions).Parse(rawTemplate)
	if err != nil {
		return err
	}

	var execData any = data
	var (
		hooks   []globalRenderHook
		globals []fastVal
		pooled  []any
	)
	if hooksPtr := globalRenderHooks.Load(); hooksPtr != nil && len(*hooksPtr) > 0 {
		hooks = *hooksPtr
		acquireRenderGlobals(c, hooks, &globals, &pooled)
		execData = mergeRenderData(data, globals)
	}

	err = t.Execute(&buff, execData)
	if len(pooled) > 0 {
		releaseRenderGlobals(hooks, pooled)
	}
	if lg.CheckError(err) {
		return err
	}
	c.SetHeader("Content-Type", "text/html; charset=utf-8")
	if c.status == 0 {
		c.status = 200
	}
	c.SetStatus(c.status)
	_, err = buff.WriteTo(c.ResponseWriter)
	if lg.CheckError(err) {
		return err
	}
	return nil
}

func (c *Context) IsAuthenticated(key ...string) bool {
	var k string
	if len(key) > 0 {
		k = key[0]
	} else {
		k = "user"
	}
	if user, _ := c.GetKey(k); user != nil {
		return true
	} else {
		return false
	}
}

// User is alias of c.Keys but have key default to 'user'
func (c *Context) User(key ...string) (any, bool) {
	var k string
	if len(key) > 0 {
		k = key[0]
	} else {
		k = "user"
	}
	return c.GetKey(k)
}

// GetKey return request context value for given key
func (c *Context) GetKey(key string) (any, bool) {
	v := c.Request.Context().Value(ContextKey(key))
	if v != nil {
		return v, true
	} else {
		return nil, false
	}
}

func (c *Context) SetKey(key string, value any) {
	ctx := context.WithValue(c.Request.Context(), ContextKey(key), value)
	c.Request = c.Request.WithContext(ctx)
}

func (c *Context) Error(errorMsg any) {
	if c.status == 0 || c.status == http.StatusOK {
		c.status = http.StatusBadRequest
	}
	jb := acquireJSONBuf()
	buf := append(jb.buf, `{"error":`...)
	var err error
	if s, ok := errorMsg.(string); ok {
		buf = appendQuotedJSONString(buf, s)
	} else {
		buf, err = appendJSONDepth(buf, errorMsg, 1)
		if err != nil {
			jb.buf = buf
			releaseJSONBuf(jb)
			c.writeJSONError(err)
			return
		}
	}
	buf = append(buf, '}', '\n')
	c.writeJSONResponse(buf)
	jb.buf = buf
	releaseJSONBuf(jb)
}

func (c *Context) Success(successMsg any) {
	if c.status == 0 {
		c.status = http.StatusOK
	}
	jb := acquireJSONBuf()
	buf := append(jb.buf, `{"success":`...)
	var err error
	if s, ok := successMsg.(string); ok {
		buf = appendQuotedJSONString(buf, s)
	} else {
		buf, err = appendJSONDepth(buf, successMsg, 1)
		if err != nil {
			jb.buf = buf
			releaseJSONBuf(jb)
			c.writeJSONError(err)
			return
		}
	}
	buf = append(buf, '}', '\n')
	c.writeJSONResponse(buf)
	jb.buf = buf
	releaseJSONBuf(jb)
}

func (c *Context) Return(kvs ...any) {
	if c.status == 0 {
		c.status = http.StatusOK
	}
	for i := 0; i < len(kvs); i += 2 {
		if _, ok := kvs[i].(string); !ok {
			lg.ErrorC("expected key to be string in c.Return kv pairs")
			return
		}
	}

	pairs := len(kvs) / 2
	jb := acquireJSONBuf()
	buf := append(jb.buf, '{')
	wrote := false
	for p := 0; p < pairs; p++ {
		key := kvs[2*p].(string)
		// Last occurrence of duplicate keys wins, matching map[string]any overwrite semantics.
		overwritten := false
		for q := p + 1; q < pairs; q++ {
			if kvs[2*q].(string) == key {
				overwritten = true
				break
			}
		}
		if overwritten {
			continue
		}
		if wrote {
			buf = append(buf, ',')
		}
		wrote = true
		buf = append(buf, '"')
		buf = appendEscapedJSONBody(buf, key)
		buf = append(buf, '"', ':')
		var err error
		buf, err = appendJSONDepth(buf, kvs[2*p+1], 1)
		if err != nil {
			jb.buf = buf
			releaseJSONBuf(jb)
			c.writeJSONError(err)
			return
		}
	}
	buf = append(buf, '}', '\n')
	c.writeJSONResponse(buf)
	jb.buf = buf
	releaseJSONBuf(jb)
}

func (c *Context) Flush() bool {
	f, ok := c.ResponseWriter.(http.Flusher)
	if ok {
		f.Flush()
	}
	return ok
}

// BodyJson get json body from request and return map
func (c *Context) BodyJson() map[string]any {
	defer c.Request.Body.Close()
	body, err := io.ReadAll(c.Request.Body)
	if err != nil {
		lg.Error("error reading body", "err", err)
		return nil
	}

	d := map[string]any{}
	if err := json.Unmarshal(body, &d); err != nil {
		lg.Error("error unmarshaling body", "err", err)
		return nil
	}
	return d
}

// BodyStruct decodes request body into struct
func (c *Context) BodyStruct(dest any) error {
	bodyM := c.BodyJson()
	return kstrct.FillM(dest, bodyM)
}

// BindBody scans body to struct, default json
func (c *Context) BindBody(strctPointer any, isXML ...bool) error {
	defer c.Request.Body.Close()
	body, err := io.ReadAll(c.Request.Body)
	if err != nil {
		return err
	}
	d := map[string]any{}
	if len(isXML) > 0 && isXML[0] {
		if err := xml.Unmarshal(body, &d); err != nil {
			return err
		}
	} else {
		if err := json.Unmarshal(body, &d); err != nil {
			return err
		}
	}

	return kstrct.FillM(strctPointer, d)
}

func (c *Context) BodyText() string {
	defer c.Request.Body.Close()
	b, err := io.ReadAll(c.Request.Body)
	if lg.CheckError(err) {
		return ""
	}
	return string(b)
}

func (c *Context) AddSSEHeaders() {
	controller := http.NewResponseController(c.ResponseWriter)
	controller.SetReadDeadline(time.Time{})
	controller.SetWriteDeadline(time.Time{})
	c.ResponseWriter.Header().Add("Content-Type", "text/event-stream")
	c.ResponseWriter.Header().Add("Cache-Control", "no-cache")
	c.ResponseWriter.Header().Add("Connection", "keep-alive")
}

// Redirect redirect the client to the specified path with a custom code, default status 307
func (c *Context) Redirect(path string) {
	if c.status == 0 {
		c.status = http.StatusTemporaryRedirect
	}
	http.Redirect(c.ResponseWriter, c.Request, path, c.status)
}

// ServeFile serve a file from handler
func (c *Context) ServeFile(content_type, path_to_file string) {
	c.SetHeader("Content-Type", content_type)
	http.ServeFile(c.ResponseWriter, c.Request, path_to_file)
}

// ServeEmbededFile serve an embeded file from handler
func (c *Context) ServeEmbededFile(content_type string, embed_file []byte) {
	c.SetHeader("Content-Type", content_type)
	_, err := c.ResponseWriter.Write(embed_file)
	lg.CheckError(err)
}

func (c *Context) ParseMultipartForm(maxSize ...int64) (formData url.Values, formFiles map[string][]*multipart.FileHeader) {
	// Default max size to 32MB if not specified
	maxMemory := int64(32 << 20)
	if len(maxSize) > 0 {
		maxMemory = maxSize[0]
	}

	// Check Content-Length header first
	if c.Request.ContentLength > maxMemory {
		return nil, nil
	}

	// Set the max request size
	c.Request.Body = http.MaxBytesReader(c.ResponseWriter, c.Request.Body, maxMemory)

	// Parse the multipart form with memory limit
	if err := c.Request.ParseMultipartForm(maxMemory); err != nil {
		return nil, nil
	}

	// Safe cleanup after successful parsing
	if c.Request.MultipartForm != nil {
		_ = c.Request.MultipartForm.RemoveAll()
	}
	if c.Request.Body != nil {
		_ = c.Request.Body.Close()
	}

	return c.Request.Form, c.Request.MultipartForm.File
}

// SaveFile save file to path
func (c *Context) SaveFile(fileheader *multipart.FileHeader, path string) error {
	return SaveMultipartFile(fileheader, path)
}

// SaveMultipartFile Save MultipartFile
func SaveMultipartFile(fh *multipart.FileHeader, path string) (err error) {
	var (
		f  multipart.File
		ff *os.File
	)
	f, err = fh.Open()
	if err != nil {
		return
	}

	var ok bool
	if ff, ok = f.(*os.File); ok {
		if err = f.Close(); err != nil {
			return
		}
		if os.Rename(ff.Name(), path) == nil {
			return nil
		}

		// Reopen f for the code below.
		if f, err = fh.Open(); err != nil {
			return
		}
	}

	defer func() {
		e := f.Close()
		if err == nil {
			err = e
		}
	}()

	if ff, err = os.Create(path); err != nil {
		return
	}
	defer func() {
		e := ff.Close()
		if err == nil {
			err = e
		}
	}()
	_, err = copyZeroAlloc(ff, f)
	return
}

// UploadFile upload received_filename into folder_out and return url,fileByte,error
func (c *Context) UploadFile(received_filename, folder_out string, acceptedFormats ...string) (string, []byte, error) {
	_, formFiles := c.ParseMultipartForm()

	url := ""
	data := []byte{}
	for inputName, files := range formFiles {
		var buff bytes.Buffer
		if received_filename == inputName {
			f := files[0]
			file, err := f.Open()
			if lg.CheckError(err) {
				return "", nil, err
			}
			defer file.Close()
			// copy the uploaded file to the buffer
			if _, err := io.Copy(&buff, file); err != nil {
				return "", nil, err
			}

			data_string := buff.String()

			rr := GetFirstRouter()
			// make DIRS if not exist
			err = os.MkdirAll(rr.Config.MediaDir+"/"+folder_out+"/", 0770)
			if err != nil {
				return "", nil, err
			}
			if len(acceptedFormats) == 0 || StringContains(f.Filename, acceptedFormats...) {
				dst, err := os.Create(rr.Config.MediaDir + "/" + folder_out + "/" + f.Filename)
				if err != nil {
					return "", nil, err
				}
				defer dst.Close()
				dst.Write([]byte(data_string))

				url = rr.Config.MediaDir + "/" + folder_out + "/" + f.Filename
				data = []byte(data_string)
			} else {
				lg.Error("not handled", "fname", f.Filename)
				return "", nil, fmt.Errorf("expecting filename to finish to be %v", acceptedFormats)
			}
		}

	}
	return url, data, nil
}

func (c *Context) UploadFiles(received_filenames []string, folder_out string, acceptedFormats ...string) ([]string, [][]byte, error) {
	_, formFiles := c.ParseMultipartForm()
	urls := []string{}
	datas := [][]byte{}
	for inputName, files := range formFiles {
		var buff bytes.Buffer
		if len(files) > 0 && SliceContains(received_filenames, inputName) {
			for _, f := range files {
				file, err := f.Open()
				if lg.CheckError(err) {
					return nil, nil, err
				}
				defer file.Close()
				// copy the uploaded file to the buffer
				if _, err := io.Copy(&buff, file); err != nil {
					return nil, nil, err
				}

				data_string := buff.String()
				rr := GetFirstRouter()
				// make DIRS if not exist
				err = os.MkdirAll(rr.Config.MediaDir+"/"+folder_out+"/", 0770)
				if err != nil {
					return nil, nil, err
				}
				if len(acceptedFormats) == 0 || StringContains(f.Filename, acceptedFormats...) {
					dst, err := os.Create(rr.Config.MediaDir + "/" + folder_out + "/" + f.Filename)
					if err != nil {
						return nil, nil, err
					}
					defer dst.Close()
					dst.Write([]byte(data_string))

					url := rr.Config.MediaDir + "/" + folder_out + "/" + f.Filename
					urls = append(urls, url)
					datas = append(datas, []byte(data_string))
				} else {
					lg.Error("not handled")
					return nil, nil, fmt.Errorf("file type not supported, accepted extensions: %v", acceptedFormats)
				}
			}
		}

	}
	return urls, datas, nil
}

// DELETE FILE
func (c *Context) DeleteFile(path string) error {
	err := os.Remove("." + path)
	if err != nil {
		return err
	} else {
		return nil
	}
}

// Download download data_bytes(content) asFilename(test.json,data.csv,...) to the client
func (c *Context) Download(data_bytes []byte, asFilename string) {
	bytesReader := bytes.NewReader(data_bytes)
	c.SetHeader("Content-Disposition", "attachment; filename="+strconv.Quote(asFilename))
	c.SetHeader("Content-Type", c.Request.Header.Get("Content-Type"))
	io.Copy(c.ResponseWriter, bytesReader)
}

func (c *Context) GetUserIP() string {
	IPAddress := c.Request.Header.Get("X-Real-Ip")
	if IPAddress == "" {
		IPAddress = c.Request.Header.Get("X-Forwarded-For")
	}
	if IPAddress == "" {
		IPAddress = c.Request.RemoteAddr
	}
	return IPAddress
}
