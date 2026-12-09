package main

import (
	"archive/zip"
	"bytes"
	"crypto/rand"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"time"
)

//go:embed web
var webAssets embed.FS

// defaultAddr 默认只监听本机回环地址，避免无鉴权服务暴露到局域网。
const defaultAddr = "127.0.0.1:8400"

// 上传与配置文件体积上限，以及一次提交的批量上限
const (
	maxUploadBytes   = 128 << 20 // 单个文件
	maxBatchBytes    = 512 << 20 // 一次提交的全部文件合计
	maxConfigBytes   = 8 << 20
	multipartBufSize = 1 << 20
	maxBatchFiles    = 50
)

// maxFileStemRunes 结果文件名里沿用源文件名的最大长度，超出部分截断。
const maxFileStemRunes = 80

// downloadPath 批量结果的下载接口，单个结果与 zip 共用。
const downloadPath = "/api/download"

// convMu 串行化所有转换。现有转换逻辑依赖 allPoints / gScale / idCounter /
// deviceTypeMap / workDir 等包级变量，并行执行会互相污染并产生错误结果，
// 因此「批量转换」= 一次提交、逐个文件排队跑，每个文件独占一个临时目录。
var convMu sync.Mutex

// serve 启动本地网页工具；openBrowser 为 true 时自动打开默认浏览器。
func serve(addr string, openBrowser bool) error {
	sub, err := fs.Sub(webAssets, "web")
	if err != nil {
		return err
	}

	// 启动即加载一次，保证 config 目录与默认配置文件立刻生成，页面刷新就能看到
	convMu.Lock()
	serving = true
	loadConfigs()
	convMu.Unlock()

	mux := http.NewServeMux()
	mux.HandleFunc("/api/modes", handleModes)
	mux.HandleFunc("/api/configs", handleConfigs)
	mux.HandleFunc("/api/config", handleConfigItem)
	mux.HandleFunc("/api/convert", handleConvert)
	mux.HandleFunc(downloadPath, handleDownload)
	mux.Handle("/", http.FileServer(http.FS(sub)))

	ln, realAddr, err := listenAny(addr)
	if err != nil {
		return err
	}

	// 变量名不能叫 url：会遮蔽 net/url 包（contentDisposition 里要用 url.PathEscape）
	pageURL := "http://" + realAddr + "/"
	fmt.Println("==================================================")
	fmt.Println(" Bascada 场景转换工具已启动： " + pageURL)
	fmt.Println(" 配置目录： " + configDirPath())
	printEmbeddedTemplateStatus()
	fmt.Printf(" 批量转换：一次最多 %d 个文件，串行排队执行\n", maxBatchFiles)
	fmt.Println(" 关闭本窗口或按 Ctrl+C 退出")
	fmt.Println("==================================================")
	if openBrowser {
		openInBrowser(pageURL)
	}
	return http.Serve(ln, withAccessLog(mux))
}

// printEmbeddedTemplateStatus 启动时报告内置模板就绪情况，忘替换占位骨架一眼就能看出来。
func printEmbeddedTemplateStatus() {
	for i := range modeRegistry {
		m := &modeRegistry[i]
		if m.usesEmbeddedTemplate() {
			fmt.Println(" " + m.Label + "：" + embeddedTemplateNote())
		}
	}
}

// listenAny 监听 addr；端口被占用时从指定端口起自动顺延，最多尝试 20 个。
func listenAny(addr string) (net.Listener, string, error) {
	if addr == "" {
		addr = defaultAddr
	}
	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		host, portStr = "127.0.0.1", "8400"
	}
	port, convErr := strconv.Atoi(portStr)
	if convErr != nil {
		return nil, "", fmt.Errorf("端口不合法: %s", portStr)
	}
	var lastErr error
	for p := port; p < port+20; p++ {
		ln, e := net.Listen("tcp", net.JoinHostPort(host, strconv.Itoa(p)))
		if e == nil {
			return ln, ln.Addr().String(), nil
		}
		lastErr = e
	}
	return nil, "", fmt.Errorf("没有可用端口（从 %d 起尝试）: %w", port, lastErr)
}

// openInBrowser 按操作系统打开默认浏览器；失败不影响服务运行。
func openInBrowser(pageURL string) {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", pageURL)
	case "darwin":
		cmd = exec.Command("open", pageURL)
	default:
		cmd = exec.Command("xdg-open", pageURL)
	}
	_ = cmd.Start()
}

func withAccessLog(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		path := "-"
		if r.URL != nil {
			path = r.URL.Path
		}
		h.ServeHTTP(w, r)
		fmt.Printf("[%s] %s %s\n", start.Format("15:04:05"), r.Method, path)
	})
}

func writeJSON(w http.ResponseWriter, code int, v interface{}) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]interface{}{"ok": false, "error": msg})
}

// ---------- 模式列表 ----------

// modeItem 暴露给前端的模式元数据：上传位（含是否可多选）、结果名、配置区显隐、
// 模板来源全部由它驱动，前端不需要为某个模式写特判。
type modeItem struct {
	Name          string     `json:"name"`
	Label         string     `json:"label"`
	Desc          string     `json:"desc"`
	OutputName    string     `json:"outputName"`
	OutputSuffix  string     `json:"outputSuffix"`
	UsesConfig    bool       `json:"usesConfig"`
	TemplateMode  string     `json:"templateMode"`
	TemplateNote  string     `json:"templateNote"`
	TemplateReady bool       `json:"templateReady"`
	MaxBatchFiles int        `json:"maxBatchFiles"`
	Files         []fileSpec `json:"files"`
}

func handleModes(w http.ResponseWriter, r *http.Request) {
	list := make([]modeItem, 0, len(modeRegistry))
	for i := range modeRegistry {
		m := &modeRegistry[i]
		files := make([]fileSpec, 0, len(m.Files))
		files = append(files, m.Files...)
		item := modeItem{
			Name:          m.Name,
			Label:         m.Label,
			Desc:          m.Desc,
			OutputName:    m.OutputName,
			OutputSuffix:  m.suffix(),
			UsesConfig:    m.UsesConfig,
			TemplateMode:  string(m.Template),
			TemplateReady: true,
			MaxBatchFiles: maxBatchFiles,
			Files:         files,
		}
		if m.usesEmbeddedTemplate() {
			item.TemplateNote = embeddedTemplateNote()
			item.TemplateReady = embeddedTemplateReady()
		}
		list = append(list, item)
	}
	writeJSON(w, 200, map[string]interface{}{"ok": true, "modes": list})
}

// ---------- 配置读写 ----------

type configItem struct {
	File   string `json:"file"`
	Exists bool   `json:"exists"`
	Size   int64  `json:"size"`
	Mtime  string `json:"mtime"`
}

func handleConfigs(w http.ResponseWriter, r *http.Request) {
	mode := r.URL.Query().Get("mode")
	list := make([]configItem, 0, len(configSpecs()))
	for _, s := range configSpecs() {
		if s.Hidden || !s.visibleFor(mode) {
			// Hidden 配置后端照常加载（磁盘改动生效），只是不在页面列出/编辑；
			// Modes 限定配置归属的模式：切换下拉框时只列出当前模式相关的文件。
			continue
		}
		it := configItem{File: s.File}
		if fi, err := os.Stat(configFilePath(s.File)); err == nil {
			it.Exists = true
			it.Size = fi.Size()
			it.Mtime = fi.ModTime().Format("2006-01-02 15:04:05")
		}
		list = append(list, it)
	}
	writeJSON(w, 200, map[string]interface{}{"ok": true, "dir": configDirPath(), "configs": list})
}

// handleConfigItem GET 读取配置内容（同时返回内置默认供回退）/ POST 保存配置。
// 出于数据安全，配置文件只允许覆盖、不允许删除：DELETE 一律拒绝，
// 想回退内置默认就在编辑器里「填入内置默认」后保存。
func handleConfigItem(w http.ResponseWriter, r *http.Request) {
	name := filepath.Base(r.URL.Query().Get("file"))
	s := findConfigSpec(name)
	if s == nil {
		writeErr(w, 400, "不支持的配置文件: "+name)
		return
	}
	path := configFilePath(name)

	switch r.Method {
	case http.MethodGet:
		content, exists, err := configContent(s, path)
		if err != nil {
			writeErr(w, 500, err.Error())
			return
		}
		builtin, err := configDefaultContent(s)
		if err != nil {
			writeErr(w, 500, err.Error())
			return
		}
		writeJSON(w, 200, map[string]interface{}{
			"ok":             true,
			"file":           name,
			"exists":         exists,
			"content":        content,
			"defaultContent": builtin,
		})

	case http.MethodPost:
		defer r.Body.Close()
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxConfigBytes))
		if err != nil {
			writeErr(w, 400, "读取上传内容失败: "+err.Error())
			return
		}
		var probe interface{}
		if err := json.Unmarshal(body, &probe); err != nil {
			writeErr(w, 400, "JSON 格式不正确: "+err.Error())
			return
		}
		convMu.Lock()
		defer convMu.Unlock()
		if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
			writeErr(w, 500, err.Error())
			return
		}
		if err := os.WriteFile(path, append(body, '\n'), 0644); err != nil {
			writeErr(w, 500, "写入失败: "+err.Error())
			return
		}
		loadConfigs() // 上传即生效
		writeJSON(w, 200, map[string]interface{}{"ok": true, "saved": name})

	case http.MethodDelete:
		writeErr(w, 405, "配置文件不允许删除；如需回退请编辑后「填入内置默认」再保存")

	default:
		writeErr(w, 405, "方法不支持: "+r.Method)
	}
}

// configContent 返回当前生效的配置文本：文件存在读文件，不存在则等同内置默认。
func configContent(s *configSpec, path string) (string, bool, error) {
	if b, err := os.ReadFile(path); err == nil {
		return string(b), true, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", false, err
	}
	b, err := configDefaultContent(s)
	if err != nil {
		return "", false, err
	}
	return b, false, nil
}

// configDefaultContent 序列化代码里内置的默认配置，供页面回退使用。
func configDefaultContent(s *configSpec) (string, error) {
	b, err := json.MarshalIndent(s.Defaults, "", "  ")
	if err != nil {
		return "", err
	}
	return string(b) + "\n", nil
}

// ---------- 转换（支持一次提交多个文件，串行排队） ----------

// uploadedFile 一次上传里的单个文件。
type uploadedFile struct {
	name    string
	data    []byte
	decoded bool // 原始数据文件被自动解码成场景 JSON
}

// convertJob 单个文件的转换任务：一份场景 + 一份模板（模板为空则用内置或不提供）。
type convertJob struct {
	srcName    string
	srcData    []byte
	srcDecoded bool
	tplData    []byte
}

// convertResult 单个文件的转换结果，序列化后直接由页面渲染成结果表。
type convertResult struct {
	Source   string `json:"source"`
	Filename string `json:"filename"`
	OK       bool   `json:"ok"`
	Size     int    `json:"size"`
	Error    string `json:"error,omitempty"`
	Log      string `json:"log"`
	URL      string `json:"url,omitempty"`
	Data     []byte `json:"-"`
}

// batchEntry 结果暂存区里的一条（zip 内的一项）。
type batchEntry struct {
	Name string
	Data []byte
}

func handleConvert(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, 405, "请用 POST 调用 /api/convert")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxBatchBytes)
	if err := r.ParseMultipartForm(multipartBufSize); err != nil {
		writeErr(w, 400, "表单解析失败（文件过大？）: "+err.Error())
		return
	}
	defer r.MultipartForm.RemoveAll()

	m := findMode(r.FormValue("mode"))
	if m == nil {
		writeErr(w, 400, "未知模式: "+r.FormValue("mode"))
		return
	}

	// 内置模板只校验一次（含 JSON 解析），字节复用给批次内每个任务，避免逐个文件重复解析
	var embeddedTpl []byte
	if m.usesEmbeddedTemplate() {
		if err := embeddedTemplateCheck(); err != nil {
			writeErr(w, 400, err.Error())
			return
		}
		embeddedTpl = embeddedTemplateBytes()
	}

	// 1) 逐位收集文件：多选位可以有多个，单选位只允许一个，且都做 JSON 预校验
	type slotFiles struct {
		spec  fileSpec
		items []uploadedFile
	}
	slots := make([]slotFiles, 0, len(m.Files))
	for _, f := range m.Files {
		items, err := formFiles(r, f)
		if err != nil {
			writeErr(w, 400, err.Error())
			return
		}
		if len(items) == 0 {
			if f.Required {
				writeErr(w, 400, "请选择「"+f.Label+"」对应的文件")
				return
			}
			continue
		}
		if !f.Multiple && len(items) > 1 {
			writeErr(w, 400, fmt.Sprintf("「%s」一次只能上传 1 个文件（收到 %d 个）", f.Label, len(items)))
			return
		}
		if len(items) > maxBatchFiles {
			writeErr(w, 400, fmt.Sprintf("「%s」一次最多上传 %d 个文件（收到 %d 个）", f.Label, maxBatchFiles, len(items)))
			return
		}
		for i := range items {
			it := &items[i]
			if f.AnyFile {
				continue // 原始文件（base64/gzip 文本等）不是 JSON，跳过预校验
			}
			var probe interface{}
			jsonErr := json.Unmarshal(it.data, &probe)
			if jsonErr == nil {
				continue
			}
			// AutoDecode 位：允许直接上传原始数据文件（txt 等），先自动解码成
			// 场景 JSON 再进入本模式转换，省去「先解码下载、再切模式上传」两步。
			if f.AutoDecode {
				decoded := decodeRawData(it.data, nil)
				if looksLikeScene(decoded) {
					it.data = decoded
					it.decoded = true
					continue
				}
				writeErr(w, 400, fmt.Sprintf("「%s」的 %s 既不是 JSON，自动解码后也不是 2D 场景结构（缺少 childs），请确认文件是否选对", f.Label, it.name))
				return
			}
			writeErr(w, 400, fmt.Sprintf("「%s」的 %s 不是合法的 JSON: %v", f.Label, it.name, jsonErr))
			return
		}
		slots = append(slots, slotFiles{spec: f, items: items})
	}

	// 2) 批量维度 = 第一个支持多文件的上传位；其余位（模板等）的内容被每个任务复用
	batchSlot := -1
	for i, s := range slots {
		if s.spec.Multiple {
			batchSlot = i
			break
		}
	}
	total := 1
	if batchSlot >= 0 {
		total = len(slots[batchSlot].items)
	}
	jobs := make([]convertJob, total)
	for i, s := range slots {
		if i == batchSlot {
			for j := 0; j < total; j++ {
				jobs[j].srcName = s.items[j].name
				jobs[j].srcData = s.items[j].data
				jobs[j].srcDecoded = s.items[j].decoded
			}
			continue
		}
		for j := 0; j < total; j++ {
			if s.spec.Role == roleTemplate {
				jobs[j].tplData = s.items[0].data
				continue
			}
			jobs[j].srcName = s.items[0].name
			jobs[j].srcData = s.items[0].data
			jobs[j].srcDecoded = s.items[0].decoded
		}
	}

	// 3) 串行跑完整个批次：每个任务一个独立临时目录，互不影响
	results := make([]convertResult, total)
	for i, j := range jobs {
		results[i] = runConvertJob(m, j, embeddedTpl)
	}

	// 4) 成功结果按去重后的文件名放进暂存区（同名源文件不会互相覆盖）
	taken := make(map[string]bool, len(results))
	entries := make([]batchEntry, 0, len(results))
	entryIdx := make([]int, len(results))
	for i := range results {
		entryIdx[i] = -1
		if !results[i].OK {
			continue
		}
		results[i].Filename = uniqueName(taken, results[i].Filename)
		entries = append(entries, batchEntry{Name: results[i].Filename, Data: results[i].Data})
		entryIdx[i] = len(entries) - 1
	}

	resp := map[string]interface{}{
		// HTTP 200 时 ok 恒为 true（部分失败也要把明细交给页面），整体成功与否看 allOK
		"ok":      true,
		"allOK":   len(entries) == len(results),
		"mode":    m.Name,
		"summary": map[string]int{"total": len(results), "success": len(entries), "failed": len(results) - len(entries)},
		"results": results,
	}

	if len(results) == 1 && len(entries) == 1 {
		// 只有一个文件时保持原来的单文件响应，页面直接下载 JSON，不多套一层 zip
		resp["filename"] = results[0].Filename
		resp["content"] = string(results[0].Data)
		resp["log"] = results[0].Log
		writeJSON(w, 200, resp)
		return
	}

	if len(entries) > 0 {
		b := &batch{
			id:      newBatchID(),
			zipName: fmt.Sprintf("%s-批量转换结果-%s.zip", m.fallbackName(), time.Now().Format("20060102-150405")),
			entries: entries,
		}
		putBatch(b)
		resp["zipName"] = b.zipName
		resp["downloadUrl"] = downloadPath + "?batch=" + b.id
		for i := range results {
			if entryIdx[i] >= 0 {
				results[i].URL = fmt.Sprintf("%s?batch=%s&index=%d", downloadPath, b.id, entryIdx[i])
			}
		}
	}

	fmt.Printf("批量转换完成：%d/%d 个文件成功\n", len(entries), len(results))
	writeJSON(w, 200, resp)
}

// runConvertJob 执行单个任务：建一次性临时目录 -> 写 input.json / template.json ->
// 设置 workDir 让原有转换逻辑读写该目录 -> 读回 output.json -> 删临时目录。
// 全程持有 convMu，确保包级全局状态一次只被一个转换使用。
func runConvertJob(m *modeDef, job convertJob, embeddedTpl []byte) convertResult {
	res := convertResult{Source: job.srcName, Filename: m.resultNameFor(job.srcName)}

	convMu.Lock()
	defer convMu.Unlock()

	dir, err := os.MkdirTemp("", "bascada-conv-")
	if err != nil {
		res.Error = "创建临时工作目录失败: " + err.Error()
		return res
	}
	defer os.RemoveAll(dir)

	var notes []string
	if len(job.srcData) > 0 {
		if err := os.WriteFile(filepath.Join(dir, sourceFileName), job.srcData, 0644); err != nil {
			res.Error = "写入场景文件失败: " + err.Error()
			return res
		}
	} else {
		notes = append(notes, "场景文件：本次复用 exe 旁现有的 "+sourceFileName)
	}
	if job.srcDecoded {
		notes = append(notes, "源文件：检测为原始数据，已自动解码为 2D 场景 JSON 后转换")
	}

	switch {
	case len(job.tplData) > 0:
		if err := os.WriteFile(filepath.Join(dir, templateFileName), job.tplData, 0644); err != nil {
			res.Error = "写入模板文件失败: " + err.Error()
			return res
		}
		notes = append(notes, "目标模板：使用上传的模板")
	case len(embeddedTpl) > 0:
		if err := os.WriteFile(filepath.Join(dir, templateFileName), embeddedTpl, 0644); err != nil {
			res.Error = "写入内置模板失败: " + err.Error()
			return res
		}
		notes = append(notes, fmt.Sprintf("目标模板（已编译进 exe，无需上传）：约 %d KB", embeddedTemplateSizeKB()))
	}

	// 关键：必须把数据根目录切到本次临时目录。workDir 为空时 paths.go 会退回 exe 目录，
	// 就会出现「input.json 已写进临时目录、转换却报缺少 input.json」。
	prevWork := workDir
	workDir = dir
	// outPath 必须在 workDir 生效期间算出来，之后即使 workDir 被还原也仍然指向临时目录
	outPath := outputPath(outputFileName)
	defer func() { workDir = prevWork }()

	logText, runErr := runCaptured(m.Run)

	if len(notes) > 0 {
		logText = strings.Join(notes, "\n") + "\n" + logText
	}
	res.Log = logText
	if runErr != nil {
		res.Error = runErr.Error()
		return res
	}
	data, readErr := os.ReadFile(outPath)
	if readErr != nil {
		res.Error = "转换未生成输出文件: " + readErr.Error()
		return res
	}
	res.Data = data
	res.Size = len(data)
	res.OK = true
	return res
}

// formFiles 读取某个上传位下的全部文件（未上传时返回空切片且不报错）。
// 浏览器可能把原始文件名带上路径，只取 basename。
func formFiles(r *http.Request, spec fileSpec) ([]uploadedFile, error) {
	headers := r.MultipartForm.File[spec.Field]
	out := make([]uploadedFile, 0, len(headers))
	for _, h := range headers {
		f, err := h.Open()
		if err != nil {
			return nil, fmt.Errorf("读取「%s」失败: %w", spec.Label, err)
		}
		data, err := io.ReadAll(io.LimitReader(f, maxUploadBytes+1))
		_ = f.Close()
		if err != nil {
			return nil, fmt.Errorf("读取「%s」失败: %w", spec.Label, err)
		}
		if int64(len(data)) > maxUploadBytes {
			return nil, fmt.Errorf("「%s」的 %s 超过单文件 %d MB 限制", spec.Label, filepath.Base(h.Filename), maxUploadBytes>>20)
		}
		out = append(out, uploadedFile{name: filepath.Base(h.Filename), data: data})
	}
	return out, nil
}

// safeFileStem 从上传文件名提炼可安全用于下载的文件名主干：
// 去掉路径与扩展名，剔除 Windows/类 Unix 的非法字符与控制字符，限制长度。
func safeFileStem(name string) string {
	if name == "" {
		return ""
	}
	name = strings.TrimSpace(trimFileExt(filepath.Base(name)))

	var b strings.Builder
	for _, r := range name {
		switch {
		case r < 0x20: // 控制字符
			continue
		case strings.ContainsRune(`\/:*?"<>|`, r):
			continue
		}
		b.WriteRune(r)
	}
	stem := strings.Trim(b.String(), ". ")
	if stem == "" {
		return ""
	}
	if rs := []rune(stem); len(rs) > maxFileStemRunes {
		stem = strings.Trim(string(rs[:maxFileStemRunes]), ". ")
	}
	return stem
}

// uniqueName 保证 zip 内结果文件名不重复：不同目录下同名的画面会各自加序号。
func uniqueName(taken map[string]bool, name string) string {
	if name == "" {
		name = "转换结果" + defaultOutputSuffix
	}
	if !taken[name] {
		taken[name] = true
		return name
	}
	ext := filepath.Ext(name)
	stem := trimFileExt(name)
	for i := 2; ; i++ {
		candidate := fmt.Sprintf("%s-%d%s", stem, i, ext)
		if !taken[candidate] {
			taken[candidate] = true
			return candidate
		}
	}
}

// ---------- 批量结果暂存与下载 ----------

const (
	batchTTL       = 30 * time.Minute // 结果在内存里保留多久
	maxLiveBatches = 8                // 最多同时保留几批，超出丢弃最旧的，避免内存无限增长
)

type batch struct {
	id      string
	zipName string
	entries []batchEntry
	created time.Time
}

var (
	batchMu     sync.Mutex
	liveBatches = map[string]*batch{}
)

func newBatchID() string {
	var buf [8]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return strconv.FormatInt(time.Now().UnixNano(), 36)
	}
	return hex.EncodeToString(buf[:])
}

// putBatch 存入一批结果，并顺手清理过期与超量的历史批次。
func putBatch(b *batch) *batch {
	batchMu.Lock()
	defer batchMu.Unlock()

	now := time.Now()
	for id, item := range liveBatches {
		if now.Sub(item.created) > batchTTL {
			delete(liveBatches, id)
		}
	}
	for len(liveBatches) >= maxLiveBatches {
		var oldestID string
		var oldest time.Time
		for id, item := range liveBatches {
			if oldestID == "" || item.created.Before(oldest) {
				oldestID, oldest = id, item.created
			}
		}
		delete(liveBatches, oldestID)
	}

	b.created = now
	liveBatches[b.id] = b
	return b
}

func getBatch(id string) *batch {
	if id == "" {
		return nil
	}
	batchMu.Lock()
	defer batchMu.Unlock()
	b := liveBatches[id]
	if b == nil {
		return nil
	}
	if time.Since(b.created) > batchTTL {
		delete(liveBatches, id)
		return nil
	}
	return b
}

// handleDownload 不带 index 时返回整批 zip，带 index 时返回批内某个结果 JSON。
func handleDownload(w http.ResponseWriter, r *http.Request) {
	b := getBatch(r.URL.Query().Get("batch"))
	if b == nil {
		writeErr(w, 404, "转换结果已过期或不存在，请重新转换")
		return
	}

	if s := r.URL.Query().Get("index"); s != "" {
		idx, err := strconv.Atoi(s)
		if err != nil || idx < 0 || idx >= len(b.entries) {
			writeErr(w, 400, "结果序号不合法")
			return
		}
		e := b.entries[idx]
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Content-Disposition", contentDisposition(e.Name))
		_, _ = w.Write(e.Data)
		return
	}

	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", contentDisposition(b.zipName))
	if err := writeBatchZip(w, b.entries); err != nil {
		fmt.Fprintf(os.Stderr, "打包 zip 失败: %v\n", err) // 头已发出，只能记日志
	}
}

// writeBatchZip 用标准库 archive/zip 打包，不引入任何第三方依赖。
func writeBatchZip(w io.Writer, entries []batchEntry) error {
	zw := zip.NewWriter(w)
	for _, e := range entries {
		fw, err := zw.CreateHeader(&zip.FileHeader{
			Name:     filepath.ToSlash(e.Name),
			Method:   zip.Deflate,
			Modified: time.Now(),
		})
		if err != nil {
			return err
		}
		if _, err := fw.Write(e.Data); err != nil {
			return err
		}
	}
	return zw.Close()
}

// contentDisposition 中文名走 RFC 5987 的 filename*，同时给出 ASCII 兜底，
// 保证各类浏览器与命令行下载工具都能拿到正确文件名。
func contentDisposition(name string) string {
	fallback := asciiFallback(name)
	return fmt.Sprintf(`attachment; filename="%s"; filename*=UTF-8''%s`, fallback, url.PathEscape(name))
}

func asciiFallback(name string) string {
	var b strings.Builder
	for _, r := range name {
		if r > 127 || r == '"' || r == '\\' || r < 0x20 {
			b.WriteRune('_')
			continue
		}
		b.WriteRune(r)
	}
	s := b.String()
	if len(s) > 120 {
		s = s[len(s)-120:] // 保留尾部，序号与扩展名更有用
	}
	return s
}

// looksLikeScene 快速检查解码结果是否是 device 转换能消费的场景结构
// （顶层 childs 非空且 childs[0] 自身也带 childs），避免 runDevice 里
// 类型断言直接 panic，只给用户留下一段栈信息。
func looksLikeScene(data []byte) bool {
	var m map[string]interface{}
	if err := json.Unmarshal(data, &m); err != nil {
		return false
	}
	childs, ok := m["childs"].([]interface{})
	if !ok || len(childs) == 0 {
		return false
	}
	scene, ok := childs[0].(map[string]interface{})
	if !ok {
		return false
	}
	_, ok = scene["childs"].([]interface{})
	return ok
}

// ---------- 输出捕获 ----------

// runCaptured 执行 fn 并完整捕获其标准输出（转换过程打印的进度与 deviceId 登记信息），
// 同时把日志原样回显到服务控制台。fn 里的 panic 被收敛成 error，服务进程不受影响。
func runCaptured(fn func()) (logText string, err error) {
	orig := os.Stdout
	pipeR, pipeW, pipeErr := os.Pipe()
	if pipeErr != nil {
		fn() // 捕获失败也不能妨碍转换
		return "", nil
	}

	var buf bytes.Buffer
	done := make(chan struct{})
	go func() {
		_, _ = io.Copy(&buf, pipeR) // 并发抽干管道，避免输出超过管道缓冲时阻塞转换
		close(done)
	}()
	os.Stdout = pipeW

	defer func() {
		if rec := recover(); rec != nil {
			if fe, ok := rec.(fatalErr); ok {
				err = fe
			} else {
				fmt.Fprintf(os.Stderr, "转换异常: %v\n%s\n", rec, debug.Stack())
				err = fmt.Errorf("转换失败: %v", rec)
			}
		}
		_ = pipeW.Close()
		<-done
		os.Stdout = orig
		logText = buf.String()
		if buf.Len() > 0 {
			_, _ = orig.Write(buf.Bytes())
		}
	}()

	fn()
	return "", nil
}
