package main

import (
	"path/filepath"
	"strings"
)

// fileRole 上传位的内部角色：转换逻辑仍按原有约定读写 input.json / template.json，
// 用户实际上传的文件名由页面 Label 说明，与此处角色一一对应即可，二者互不影响。
// roleSource 同时决定结果文件的下载名取自哪个上传文件。
type fileRole string

const (
	roleSource   fileRole = "source"   // 落盘为 input.json，并提供结果文件名主干
	roleTemplate fileRole = "template" // 落盘为 template.json
)

// templateSource 目标模板的来源。
type templateSource string

const (
	// tplSourceUpload 由用户在页面上传模板（Files 中 role 为 roleTemplate 的上传位）
	tplSourceUpload templateSource = "upload"
	// tplSourceEmbedded 使用编译进 exe 的内置模板，页面不再提供该上传位
	tplSourceEmbedded templateSource = "embedded"
	// tplSourceNone 该模式不需要目标模板（如参数看板生成、原始数据解码）
	tplSourceNone templateSource = "none"
)

// defaultOutputSuffix 结果文件名后缀，模式未单独声明时使用。
const defaultOutputSuffix = "-转换结果.json"

// fileSpec 一个上传位。Field 是 multipart 表单键；Multiple 为 true 时该位可以一次选择
// 多个文件（批量转换），此时该位就是批量维度，其他位的内容被每个任务复用。
// 新增模式可自由声明所需文件，前端按这个列表渲染，不需要改页面代码。
type fileSpec struct {
	Field    string   `json:"field"`
	Role     fileRole `json:"role"` // 透出给前端，用于预览结果文件名
	Label    string   `json:"label"`
	Tip      string   `json:"tip"`
	Required bool     `json:"required"`
	Multiple bool     `json:"multiple"`
	// AnyFile 为 true 时该位接受任意文件（不做 .json 类型限制，服务端也跳过 JSON 预校验），
	// 供「原始数据解码提取」这类输入不是 JSON 的模式使用。
	AnyFile bool `json:"anyFile"`
	// AutoDecode 为 true 时该位接受原始数据文件（txt 等）：内容不是合法 JSON 时，
	// 服务端先走 decode 的解包流程，解出满足场景结构的 JSON 后直接进入本模式转换，
	// 省去用户「先跑解码、下载 JSON、再切模式上传」的两步操作。前端行为与 AnyFile 一致。
	AutoDecode bool `json:"autoDecode"`
}

// localName 该上传位在临时工作目录里的固定文件名。
func (f fileSpec) localName() string {
	if f.Role == roleTemplate {
		return templateFileName
	}
	return sourceFileName
}

// modeDef 一种转换模式。前端下拉框、上传位、下载文件名、配置区显隐、命令行校验、
// Web 转换接口全部由这张表驱动，新增模式只需往 modeRegistry 里追加一项。
type modeDef struct {
	Name  string
	Label string
	Desc  string
	// OutputSuffix 结果下载名后缀：上传的源文件名（去扩展名）+ 该后缀
	OutputSuffix string
	// OutputName 取不到上传文件名时的兜底下载名（例如源文件名为空或全是非法字符）
	OutputName string
	// UsesConfig 该模式是否会读取 config 下的转换配置。
	// 目前 device（runDevice -> loadConfigs）与 collect（runCollectNodes -> loadConfigs）
	// 用到，前端据此控制「转换配置」卡片的显隐与配置列表的加载。
	UsesConfig bool
	// Template 目标模板来源；none 表示该模式不需要模板。
	Template templateSource
	// Files 该模式需要的输入文件，顺序即页面从上到下的展示顺序
	Files []fileSpec
	// Run 直接调用该模式原有的转换入口，转换逻辑与命令行完全一致；
	// 输入/输出位置由 paths.go 里的 workDir 决定，因此这里不需要任何参数。
	Run func()
}

func (m *modeDef) suffix() string {
	if m.OutputSuffix == "" {
		return defaultOutputSuffix
	}
	return m.OutputSuffix
}

// fallbackName 兜底下载名主干。
func (m *modeDef) fallbackName() string {
	stem := trimFileExt(filepath.Base(m.OutputName))
	if stem == "" {
		return "转换结果"
	}
	return stem
}

// usesEmbeddedTemplate 目标模板是否编译在程序里。
func (m *modeDef) usesEmbeddedTemplate() bool { return m.Template == tplSourceEmbedded }

// sourceFieldOf 返回该模式用于取结果名的上传位字段名（角色为 source 的第一项）。
func (m *modeDef) sourceFieldOf() string {
	for _, f := range m.Files {
		if f.Role == roleSource {
			return f.Field
		}
	}
	return ""
}

// resultNameFor 单个任务的结果下载名：该任务的源文件名（去扩展名、清非法字符）+ 模式后缀。
// 取不到时回落到模式自带的 OutputName，保证结果名永不为空。
func (m *modeDef) resultNameFor(srcName string) string {
	if stem := safeFileStem(srcName); stem != "" {
		return stem + m.suffix()
	}
	return m.fallbackName() + m.suffix()
}

var modeRegistry = []modeDef{
	{
		Name:         "device",
		Label:        "2D 场景画布转换",
		Desc:         "把源场景重画为固定尺寸画布：设备图标按类型映射，连线按颜色取图，状态点位绑定测点；支持一次上传多个画面批量转换",
		OutputSuffix: defaultOutputSuffix,
		OutputName:   "2D场景-转换结果.json",
		UsesConfig:   true,
		// 画布模板固定，随程序编译发布，运维只需上传场景文件
		Template: tplSourceEmbedded,
		Files: []fileSpec{
			{
				Field: "scene", Role: roleSource, Required: true, Multiple: true, AutoDecode: true,
				Label: "场景文件（2D 场景 JSON 或原始数据 txt，可多选）",
				Tip:   "可直接上传从 NZ 系统复制的原始数据文件（txt 等），服务端自动解码为场景 JSON 后转换；已解码好的 JSON 也照常支持；可一次选择多个文件排队转换",
			},
		},
		Run: func() {
			// 服务常驻，多次转换之间必须清空上一轮遗留的锚点表，
			// 否则不同场景同名 id 的坐标会互相污染。
			allPoints = make(map[string]anchor)
			runDevice()
		},
	},
	{
		Name:         "collect",
		Label:        "参数看板组件生成",
		Desc:         "把带标题（LableNode）与测点（TextNode）的场景 JSON 解析为参数看板组件：支持 label 标签配对与 title 标题区域两种布局；解析配置在「转换配置」里在线编辑 params_board.json，保存即生效；支持多场景批量转换",
		OutputSuffix: "-组件配置.json",
		OutputName:   "组件配置-转换结果.json",
		UsesConfig:   true,
		Template:     tplSourceNone,
		Files: []fileSpec{
			{
				Field: "scene", Role: roleSource, Required: true, Multiple: true,
				Label: "场景文件（含标题与测点，可多选）",
				Tip:   "带 LableNode 标题、TextNode 测点的场景 JSON，可一次选择多个文件排队转换",
			},
		},
		Run: runCollectNodes,
	},
	{
		Name:         "decode",
		Label:        "原始数据解码提取",
		Desc:         "把 base64 / gzip / data URI 多层嵌套的原始数据层层解开，输出最终的 JSON 文件；支持一次上传多个文件批量提取，结果自动下载",
		OutputSuffix: "-解码结果.json",
		OutputName:   "解码结果.json",
		Template:     tplSourceNone,
		Files: []fileSpec{
			{
				Field: "raw", Role: roleSource, Required: true, Multiple: true, AnyFile: true,
				Label: "原始文件（待解码，可多选）",
				Tip:   "H4sI 开头、data:...;base64, 开头或普通 base64 文本文件均可（不限扩展名）；多个文件批量解码，结果打包 zip",
			},
		},
		Run: runDecodeRaw,
	},
}

// findMode 按名称查找模式定义，不存在返回 nil。
func findMode(name string) *modeDef {
	for i := range modeRegistry {
		if modeRegistry[i].Name == name {
			return &modeRegistry[i]
		}
	}
	return nil
}

// trimFileExt 去掉文件名最后一段扩展名。
func trimFileExt(name string) string {
	if ext := filepath.Ext(name); ext != "" {
		name = strings.TrimSuffix(name, ext)
	}
	return name
}

// configSpec 描述一个可在页面上下载 / 编辑 / 上传的配置文件。
// File 同时充当白名单，接口据此拒绝路径穿越；Defaults 是内置默认值，
// 既用于首次自动生成配置文件，也用于页面上的「填入内置默认」回退。
type configSpec struct {
	File     string
	Target   interface{}
	Defaults interface{}
	Reload   func()
	Hidden   bool
	// Modes 该配置所属的转换模式；为空表示所有模式都展示。
	// 只影响 /api/configs 的页面列表（切换下拉框时显示不同的配置文件），
	// loadConfigs 仍照常加载全部条目，命令行转换不受影响。
	Modes []string
}

// visibleFor 该配置在指定模式下是否展示；mode 为空（未指定）时全部展示。
func (s configSpec) visibleFor(mode string) bool {
	if mode == "" || len(s.Modes) == 0 {
		return true
	}
	for _, m := range s.Modes {
		if m == mode {
			return true
		}
	}
	return false
}

// configSpecs 必须与各转换入口读取的配置文件保持一致：
// 新增配置项时这里也要加，否则页面上看不到该文件（不影响转换本身）。
func configSpecs() []configSpec {
	return []configSpec{
		{File: "en_map.json", Target: &enMap, Defaults: defaultEnMap, Hidden: true},
		{
			File:     "color_to_img_base.json",
			Target:   &colorToImgBase,
			Defaults: defaultColorToImgBase,
			// 2D 场景转换专用：连线颜色取图配置
			Modes: []string{"device"},
			Reload: func() {
				// 配置里推荐写 hex（和 2D 编辑器一致、肉眼可读），而 pickLineImage 查表用的
				// 是源 JSON 的十进制 "R,G,B"。不展开就全部落空、线色一律退成深蓝兜底。
				// expandColorKeys 对已经是 "18,80,123" 的键原样通过，重复执行幂等。
				colorToImgBase = expandColorKeys(colorToImgBase)
			},
		},
		{
			// 2D 场景转换专用：设备 / 连线 / 文本三类图元的渲染层级顺序。
			// 保存即生效：批量转换与命令行转换都会在 runDevice 开头重新读盘。
			File:     "layer_order.json",
			Target:   &layerOrderCfg,
			Defaults: defaultLayerOrder,
			Modes:    []string{"device"},
		},
		{
			// collect 模式的看板解析配置：可在页面「转换配置」里直接编辑、保存即生效。
			// device 模式不读取该配置。
			File:     boardConfigFile,
			Target:   &boardConfig,
			Defaults: defaultBoardConfig,
			Modes:    []string{"collect"},
		},
	}
}

func findConfigSpec(name string) *configSpec {
	for _, s := range configSpecs() {
		if s.File == name {
			return &s
		}
	}
	return nil
}

func configDirPath() string { return filepath.Join(appDir(), configDir) }

func configFilePath(name string) string { return filepath.Join(configDirPath(), name) }
