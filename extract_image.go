package main

import (
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"runtime/debug"
	"sort"
	"strings"
)

// ----------------------------------------------------------------------
// imagePool 图片提取与状态图层切换。
//
// 源场景 node 上的 md5Img 指向 imagePool 的键，值是 base64+gzip 的 SVG。
//
// 美术与工具约定了三个图层 id：
//
//	SVG_base  本体底座：源文件里可能是隐藏的，四份副本统一点亮
//	SVG_ani   运行动画
//	SVG_alert 报警标识
//
// 其余图层一律视为本体。本体 id 不可预测（lgslsji 这类随机串），工具不碰。
//
// 本体图 <md5>.svg 按解析出来的原样落盘，再以它为底生成四份副本：
//
//	停止   SVG_ani=none, SVG_alert=none, SVG_base=block（存在才写）
//	正常   与停止内容完全一致，单独落一份副本
//	运行   停止 + SVG_ani=block
//	报警   停止 + SVG_alert=block
//
// 取图规则：
//
//	同时配了 onOffParam 和 faultParam：
//	    停止 -> -停止.svg，运行 -> -运行.svg
//	    正常 -> 透明方块.png（fault 层叠在 onOff 层之上，不透明会盖掉动画）
//	    故障 -> -报警.svg
//	只配了其中一个参数：
//	    不做透明处理，停止/运行/正常/报警各取自己的副本
//
// 副本没生成就回落本体原图，绝不引用磁盘上不存在的文件。
//
// 不做 PNG 栅格化：Go 标准库没有 SVG 渲染能力，Python 版靠 resvg / cairosvg /
// playwright 等外部库补齐，引入会破坏「零第三方依赖 + 交叉编译单文件」的现状。
// ----------------------------------------------------------------------

const (
	// imageModeName 子命令名：bascada-util.exe image -i xxx.json
	imageModeName = "image"
	// imagePoolKey 源 JSON 中承载图片资源的字段名
	imagePoolKey = "imagePool"
	// md5ImgKey 源 node 上指向 imagePool 键名的属性
	md5ImgKey = "md5Img"
	// gzipB64Magic base64 后的 gzip 头，所有压缩图片数据都以它开头
	gzipB64Magic = "H4sI"
	// maxDataURLDepth data URI 最多剥离层数，防畸形数据把循环吃死
	maxDataURLDepth = 3
	// failDirName 解压失败样本的复盘目录（导出目录的同级）
	failDirName = "fail"
)

// 约定的图层 id 与 display 取值。除这三个 id 外的图层一律视为本体，工具不碰。
const (
	layerIDBase  = "SVG_base"
	layerIDAni   = "SVG_ani"
	layerIDAlert = "SVG_alert"

	dispBlock = "block"
	dispNone  = "none"
)

// 状态标识名，与源 JSON enumValues 的中文描述直接对齐，出问题时照着状态名就能找到文件。
const (
	stopSuffix   = "停止"
	runSuffix    = "运行"
	normalSuffix = "正常"
	alertSuffix  = "报警"
)

const transparentImgName = "透明方块.png"

// svgVariant 一份状态副本的图层组合：on 里的图层必须存在并被设成 block，
// off 里的图层存在就设成 none。本体图层不在这张表里，工具不碰。
type svgVariant struct {
	suffix string
	on     []string
	off    []string
}

// svgVariants 四份状态副本。全部以本体原图为底、都会点亮 SVG_base；
// on 为空表示该状态不点亮任何约定层（停止/正常）。
var svgVariants = []svgVariant{
	// 停止 = 本体 + SVG_base 点亮 + 动画/报警关闭
	{suffix: stopSuffix, off: []string{layerIDAni, layerIDAlert}},
	// 正常 = 与停止内容完全一致，单独落一份副本
	{suffix: normalSuffix, off: []string{layerIDAni, layerIDAlert}},
	// 运行 = 停止 + SVG_ani=block
	{suffix: runSuffix, on: []string{layerIDAni}, off: []string{layerIDAlert}},
	// 报警 = 停止 + SVG_alert=block
	{suffix: alertSuffix, on: []string{layerIDAlert}, off: []string{layerIDAni}},
}

// stopStates onOff 层的「停止」类取值：取 -停止.svg。没列进来的取值按「运行」处理。
var stopStates = map[string]bool{
	"停止": true, "关机": true, "待机": true, "关到位": true, "关闭": true, "无": true,
	"未到位": true,
}

// normalStates 常态取值。设备也可能把「正常/故障」配在 onOffParam 上而不是
// faultParam 上，这时「正常」是开关语义，必须给实体本体图（见 stateVariantSuffix）。
var normalStates = map[string]bool{
	"正常": true, "无": true, "未告警": true,
}

// alertStates 「报警」类取值：取 -报警.svg。
var alertStates = map[string]bool{
	"故障": true, "告警": true, "报警": true, "异常": true,
}

// extractStat 一次图片提取的统计。
type extractStat struct {
	total     int // imagePool 收集到的条目数
	exported  int // 成功写出的原图数
	variants  int // 成功写出的状态副本数（停止/正常/运行/报警）
	failed    int // 解压或写盘失败数
	notSVG    int // 解压结果不像 SVG 的条目数
	noLayers  int // 未找到 SVG_ani/SVG_alert、只剩停止/正常副本可用的条目数
	nonString int // imagePool 里值不是字符串的条目数
}

// sceneImage 一个 imagePool 键对应的所有落盘图片。
// url 是本体原图 <md5>.svg；四份状态副本按状态标识登记，取不到时回落它。
type sceneImage struct {
	url      string            // 本体原图 URL，即 <md5>.svg
	variants map[string]string // 状态标识 -> 副本 URL
}

// sceneImages 本次源 JSON 里 imagePool 键名 -> 已落盘图片。
// 由 exportImagePool 整体重建：服务常驻时绝不能增量累积，
// 否则上一个画面的图片会让本次转换误判「这张图存在」。
var sceneImages = map[string]sceneImage{}

// layerSpec 一个约定图层：id 用于和状态表对齐，re 用于定位它的开始标签。
// 正则的标签名部分是通配的，<g id="SVG_ani"> 与 <path id="SVG_ani"> 都能命中。
type layerSpec struct {
	id string
	re *regexp.Regexp
}

// layerSpecs 控制 on/off 切换与「有没有约定图层」判断，遍历顺序固定，
// 保证同一份输入多次转换产出字节一致。
var layerSpecs = []layerSpec{
	{layerIDAni, nil},
	{layerIDAlert, nil},
}

const (
	extSVG = ".svg"
	extPNG = ".png"
	extGIF = ".gif"
	extJPG = ".jpg"
	extBMP = ".bmp"
	extWeb = ".webp"
)

func init() {
	for i := range layerSpecs {
		layerSpecs[i].re = layerTagPattern(layerSpecs[i].id)
	}
}

// layerTagPattern 匹配携带指定 id 的开始标签。
// 属性串里必须有 id="SVG_xxx"，因此 <use xlink:href="#SVG_alert"> 这类引用不会被误改。
// 用 [^>]* 简化，前提是编辑器导出的属性值里不含 ">"。
func layerTagPattern(id string) *regexp.Regexp {
	return regexp.MustCompile(`(?is)<[A-Za-z][\w:.-]*([^>]*\bid=["']` + regexp.QuoteMeta(id) + `["'][^>]*)>`)
}

func layerRe(id string) *regexp.Regexp {
	for _, ls := range layerSpecs {
		if ls.id == id {
			return ls.re
		}
	}
	return nil
}

// baseLayerRe 定位 SVG_base。它不参与「是否存在约定图层」的判断，
// 只在生成四份副本时被无条件点亮：美术可能只在特定画面里开这个底座。
var baseLayerRe = layerTagPattern(layerIDBase)

// isConventionalID 是否为约定图层 id。
func isConventionalID(id string) bool {
	return id == layerIDAni || id == layerIDAlert || id == layerIDBase
}

// styleAttrRe 匹配标签属性里的 style="..." 或 style='...'。
// Go 的 RE2 不支持反向引用，两种引号只能写成两个分支，group1 / group2 二选一。
var styleAttrRe = regexp.MustCompile(`(?is)\s+style\s*=\s*"([^"]*)"|\s+style\s*=\s*'([^']*)'|\s+style\s*=\s*([^\s"';>]+)`)

// displayAttrRe 匹配裸的 display="xxx" 表现属性，写内联样式前先清掉，避免两种写法并存。
var displayAttrRe = regexp.MustCompile(`(?is)\s+display\s*=\s*("[^"]*"|'[^']*'|[^\s"';>]+)`)

// idAttrRe 取属性串里的 id 值。同样因为 RE2 无反向引用而写成三个分支。
var idAttrRe = regexp.MustCompile(`(?is)\s+id\s*=\s*"([^"]*)"|\s+id\s*=\s*'([^']*)'|\s+id\s*=\s*([^\s"';>]+)`)

// attrID 返回属性串里的 id 值（去首尾空白）；没有 id 属性返回空串。
func attrID(attrs string) string {
	for _, m := range idAttrRe.FindAllStringSubmatchIndex(attrs, -1) {
		for g := 2; g+1 < len(m); g += 2 { // 三个分支只有命中的那个起始下标非负
			if m[g] >= 0 {
				return strings.TrimSpace(attrs[m[g]:m[g+1]])
			}
		}
	}
	return ""
}

// ======================================================================
// 命令行子命令
// ======================================================================

// runImageMode 执行一次图片提取并返回退出码。
// 与 runMode 一样兜底 panic，避免双击 exe 运行时异常信息一闪而过。
func runImageMode(args []string) (code int) {
	defer func() {
		if r := recover(); r != nil {
			fmt.Fprintf(os.Stderr, "\n程序异常终止: %v\n%s\n", r, debug.Stack())
			code = 2
		}
		waitForEnter()
	}()
	return runExtractImage(args)
}

// dataURLPayload 解析 data URI，返回解开后的正文与媒体类型（如 image/png）。
// 不再只看开头是不是 <svg：png/gif 的 base64 也要真正解码成二进制，
// 否则整串 data:image/png;base64,xxx 会被当成 svg 文本写进 .svg 文件。
// base64 与百分号解码都用宽松版：老平台存的数据里夹了换行，严格解码会整串失败。
func dataURLPayload(s string) (string, string, error) {
	comma := strings.IndexByte(s, ',')
	if comma < 0 {
		return "", "", fmt.Errorf("data URI 缺少逗号分隔符: %q", truncate(s, 40))
	}
	header := strings.ToLower(trimLead(s[:comma]))
	payload := s[comma+1:]

	var data string
	if strings.Contains(header, ";base64") {
		b, err := decodeBase64Loose(payload)
		if err != nil {
			return "", "", fmt.Errorf("data URI base64 解码失败: %w", err)
		}
		data = string(b)
	} else {
		data = percentDecodeLoose(payload)
	}

	media := strings.TrimPrefix(header, "data:")
	if semi := strings.IndexByte(media, ';'); semi >= 0 {
		media = media[:semi]
	}
	return data, strings.NewReplacer("\r", "", "\n", "", " ", "").Replace(media), nil
}

// imageExt 按内容头判断图片真实类型，认不出返回空串。
// Go 字符串可安全承载二进制，这里直接用魔数比较。
func imageExt(data string) string {
	b := trimLead(data)
	switch {
	case strings.HasPrefix(b, "<"):
		return extSVG
	case strings.HasPrefix(b, "\x89PNG\r\n\x1a\n"), strings.HasPrefix(b, "\x89PNG"):
		return extPNG
	case strings.HasPrefix(b, "GIF87a"), strings.HasPrefix(b, "GIF89a"):
		return extGIF
	case strings.HasPrefix(b, "\xFF\xD8\xFF"):
		return extJPG
	case strings.HasPrefix(b, "BM"):
		return extBMP
	case len(b) >= 12 && b[0:4] == "RIFF" && b[8:12] == "WEBP":
		return extWeb
	}
	return ""
}

// trimLead 去掉前导空白与 BOM，便于判断文件头。
func trimLead(s string) string {
	return strings.TrimLeft(s, " \t\r\n\uFEFF")
}

func runExtractImage(args []string) int {
	fs := flag.NewFlagSet(imageModeName, flag.ContinueOnError)
	var input, imgDir string
	fs.StringVar(&input, "i", "", "旧版场景 JSON 路径（必填）")
	fs.StringVar(&input, "input", "", "同 -i")
	fs.StringVar(&imgDir, "image-dir", "", "图片保存目录，默认 <exe目录>/bascada/2d")
	fs.Usage = usageImage
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if strings.TrimSpace(input) == "" {
		fmt.Fprintln(os.Stderr, "缺少 -i 指定的旧版 JSON 路径")
		usageImage()
		return 2
	}
	if !fileExists(input) {
		exitf("找不到输入文件：%s", input)
	}

	dir := resolveImageDir(imgDir)

	fmt.Printf("正在读取 JSON 文件: %s\n", input)
	data, err := os.ReadFile(input)
	if err != nil {
		exitf("读取失败: %s %v", input, err)
	}
	var doc interface{}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber() // 大整数不转 float64，除图片数据外的数值保持原样
	if err := dec.Decode(&doc); err != nil {
		exitf("解析失败: %s %v", input, err)
	}

	fmt.Printf("图片保存目录: %s\n", dir)
	fmt.Println("开始导出图片...")

	stat := exportImagePool(doc, dir)
	if stat.total == 0 {
		fmt.Println("!!! 整个 JSON 树中没有找到任何 imagePool 数据 !!!")
		return 0
	}

	fmt.Printf("【扫描结果】全局收集 imagePool 合计 %d 个图片资源\n", stat.total)
	if stat.nonString > 0 {
		fmt.Printf("其中 %d 个条目不是字符串数据，已忽略\n", stat.nonString)
	}
	fmt.Printf("图片导出完成: 原图 %d 张, 状态图层副本 %d 张, 失败 %d 张\n",
		stat.exported, stat.variants, stat.failed)
	if stat.notSVG > 0 {
		fmt.Printf("其中 %d 张解压结果头部不像 SVG，已按原名落盘，请人工确认\n", stat.notSVG)
	}
	if stat.noLayers > 0 {
		fmt.Printf("其中 %d 张没有 %s/%s 图层，只生成停止/正常副本\n",
			stat.noLayers, layerIDAni, layerIDAlert)
	}
	fmt.Printf("状态图命名: 本体 %s/<md5>.svg, 副本 %s/<md5>-%s.svg / -%s.svg / -%s.svg / -%s.svg\n",
		ImagePrefix, ImagePrefix, stopSuffix, normalSuffix, runSuffix, alertSuffix)
	if stat.failed > 0 {
		fmt.Printf("解压失败的原始样本已同步保存至: %s\n", failSampleDir(dir))
	}
	return 0
}

func usageImage() {
	fmt.Println("用法: bascada-util.exe image -i <旧版json> [--image-dir <目录>]")
	fmt.Println()
	fmt.Println("  -i, --input      旧版场景 JSON 路径（必填），递归扫描其中所有 imagePool")
	fmt.Println("  --image-dir      图片保存目录，默认 exe 目录下的 bascada/2d，与前端 URL 前缀一致")
	fmt.Println()
	fmt.Println("说明: 本体图按 imagePool 键名落盘为 <key>.svg，保持解析出来的原样；")
	fmt.Printf("      再以它为底生成 %s/%s/%s/%s 四份副本：\n", stopSuffix, normalSuffix, runSuffix, alertSuffix)
	fmt.Printf("      停止/正常 = 本体 + %s 点亮 + %s/%s 关闭；\n", layerIDBase, layerIDAni, layerIDAlert)
	fmt.Printf("      运行 = 停止 + %s=block；报警 = 停止 + %s=block。\n", layerIDAni, layerIDAlert)
	fmt.Printf("      同时配 onOffParam 与 faultParam 时，fault 的「正常」取写死的 %s；\n", transparentImgName)
	fmt.Println("      只配其中一个参数时不使用透明图，正常取 -正常.svg。")
	fmt.Println("不做 PNG 转换。")
}

// ======================================================================
// 与 device 转换的衔接
// ======================================================================

// extractSceneImages 供 device 转换调用：解压源场景 imagePool（含状态副本）并登记 URL。
// 目录固定取 ImagePrefix 对应位置，保证「写盘位置」与「JSON 里引用的 URL」天然一致。
func extractSceneImages(source interface{}) extractStat {
	dir := resolveImageDir("")
	stat := exportImagePool(source, dir)
	fmt.Printf("源场景图片: 原图 %d 张, 状态图层副本 %d 张, 无约定图层 %d 张, 失败 %d 张, 目录 %s\n",
		stat.exported, stat.variants, stat.noLayers, stat.failed, dir)
	return stat
}

// sourceImage 取节点自带的源场景图片（含各状态副本）。
// 只认本次真正导出成功的键：md5Img 有值但 imagePool 里没这条数据时返回 nil，
// 由调用方兜底成 defaultImgName，绝不引用磁盘上不存在的文件。
func sourceImage(node map[string]interface{}) *sceneImage {
	if node == nil {
		return nil
	}
	key := getString(node, md5ImgKey)
	if key == "" {
		return nil
	}
	si, ok := sceneImages[key]
	if !ok {
		return nil
	}
	return &si
}

// staticURL 无状态图元（纯图片节点）的取图：解析出来的 SVG 就是本体图，
// 也就是停止画面。返回 "" 只代表 imagePool 里没这张图，由 newImageElem 兜底默认图。
func (s *sceneImage) staticURL() string {
	if s == nil {
		return ""
	}
	return s.url
}

// stateCopyURL 取状态副本；副本没生成时回落本体原图，
// 保证引用到的文件一定存在，不会再掉进「暂无数据.png」。
func (s *sceneImage) stateCopyURL(suffix string) string {
	if s == nil {
		return ""
	}
	if u := s.variants[suffix]; u != "" {
		return u
	}
	return s.url
}

// stateVariantSuffix 状态中文描述 + 参数类型 -> 状态标识。
//
// 同一个词挂在不同参数上语义完全不同，所以 valueType 必须参与判定：
//   - 报警词永远优先（配错位置也不能把红叉丢了）；
//   - fault 层非报警一律常态，不再纠缠「正常/无/未告警/其他」的写法差异；
//   - onOff 层才有真正的停止/运行之分：设备也可能把「正常/故障」当开关配在
//     onOffParam 上，此时「正常」取实体 -正常.svg，绝不能变透明。
//
// 停止/正常/运行/报警四份副本都会生成，这里只负责给出后缀。
func stateVariantSuffix(valueType, state string) string {
	switch {
	case alertStates[state]:
		return alertSuffix
	case valueType == "fault":
		return normalSuffix
	case normalStates[state] && !stopStates[state]:
		// 「无」在两个表里都有：开关语境的 onOff「无」按停止（静止的本体）处理。
		// 若你的设备里 onOff「无」表示「无告警」，把 "无" 从 stopStates 删掉即可。
		return normalSuffix
	case stopStates[state]:
		return stopSuffix
	}
	return runSuffix
}

// stateImageURL 按「md5 + 状态名 + 参数类型」取图。
// 只有「fault 层常态 + 同节点还有 onOff 层」（两个参数都配了）才用写死的透明占位图：
// 故障层叠在 onOff 层之上，且只在 onOff 取值为 0 时才隐藏，设备一运行
// 故障层就在画，常态必须透明，否则整张盖掉下层正在播的 SVG_ani 动画。
// 只配了一个参数时不做透明处理，正常态拿实体 -正常.svg。
// 返回 "" 只发生在 imagePool 里根本没这张图时，由调用方兜底默认图。
func (s *sceneImage) stateImageURL(valueType, state string, hasOnOff bool) string {
	if s == nil {
		return ""
	}
	suffix := stateVariantSuffix(valueType, state)
	if suffix == normalSuffix && valueType == "fault" && hasOnOff {
		return ImagePrefix + "/" + transparentImgName
	}
	return s.stateCopyURL(suffix)
}

// ======================================================================
// 图层识别与切换
// ======================================================================

// svgChild 根 <svg> 的一个直接子元素。
type svgChild struct {
	tag        string // 已转小写的标签名
	id         string // 元素的 id 属性
	start      int    // 开始标签的 '<'
	tagEnd     int    // 开始标签 '>' 的下一位
	contentEnd int    // 整个元素结束 '>' 的下一位；未闭合时退化为 tagEnd
}

// isDefinition 定义类节点：<style>/<defs>/渐变等。
func (c svgChild) isDefinition() bool { return nonDrawableTags[c.tag] }

// isConventional 是否为约定图层（只认 id，与标签名无关）。
func (c svgChild) isConventional() bool { return isConventionalID(c.id) }

// svgEdit 一处编辑：把 [start,end) 这个开始标签的 display 设为 value。
type svgEdit struct {
	start int
	end   int
	value string
}

// svgTokenRe 按文档顺序扫描标签。分组：1=结束斜杠 2=标签名 3=属性串。
// 注释 / CDATA / 声明 / DOCTYPE 单独成支，命中时 m[4]<0，用它跳过层级计算。
var svgTokenRe = regexp.MustCompile(`(?is)<!--.*?-->|<!\[CDATA\[.*?\]\]>|<[!?][^>]*>|<(/)?([A-Za-z][\w:.-]*)((?:[^>"']|"[^"]*"|'[^']*')*)>`)

// rootSvgRe 根 <svg> 开始标签。属性串里的 ">" 已被引号分支吃掉，不会截断。
var rootSvgRe = regexp.MustCompile(`(?is)<svg((?:[^>"']|"[^"]*"|'[^']*')*)>`)

// tagHeadRe 校验区间内容确实是一个开始标签，并定位它的属性串（分组 1）。
var tagHeadRe = regexp.MustCompile(`(?is)^<[A-Za-z][\w:.-]*((?:[^>"']|"[^"]*"|'[^']*')*)>$`)

// nonDrawableTags 是「定义/说明」类节点的黑名单。
var nonDrawableTags = map[string]bool{
	"style": true, "script": true, "defs": true, "title": true, "desc": true,
	"metadata": true, "symbol": true, "marker": true, "view": true,
	"lineargradient": true, "radialgradient": true, "pattern": true,
	"filter": true, "clippath": true, "mask": true, "stop": true,
	"fedilation": true, "fegaussianblur": true, "feblend": true, "fecolormatrix": true,
	"fecomposite": true, "feoffset": true, "feflood": true, "fetileimage": true,
	"femerge": true, "fefunca": true, "fefuncr": true, "fefuncg": true, "fefuncb": true,
	"animate": true, "animatetransform": true, "animatemotion": true, "mpath": true, "set": true,
}

// scanRootChildren 按文档顺序返回根 <svg> 的所有直接子元素。
// 第二个返回值 false 表示连根标签都没定位到（畸形 SVG）。
func scanRootChildren(svg string) ([]svgChild, bool) {
	root := rootSvgRe.FindStringIndex(svg)
	if root == nil {
		return nil, false
	}
	// frames 存每个未闭合元素在 kids 里的下标（-1 = 非根级元素）；
	// 栈为空即正处于根的直接子元素层。
	frames := make([]int, 0, 16)
	kids := make([]svgChild, 0, 8)
	for _, m := range svgTokenRe.FindAllStringSubmatchIndex(svg, -1) {
		if m[1] <= root[1] {
			continue // 根开始标签本身，以及它之前的 XML 声明 / DOCTYPE
		}
		if m[4] < 0 {
			continue // 注释 / CDATA / <!...>，不参与层级计算
		}
		if m[2] >= 0 { // 结束标签
			if len(frames) == 0 {
				return kids, true // 根标签闭合，扫描结束
			}
			if idx := frames[len(frames)-1]; idx >= 0 && m[1] > kids[idx].contentEnd {
				kids[idx].contentEnd = m[1]
			}
			frames = frames[:len(frames)-1]
			continue
		}

		tag := strings.ToLower(svg[m[4]:m[5]])
		attrs := ""
		if m[6] >= 0 {
			attrs = svg[m[6]:m[7]]
		}
		idx := -1
		if len(frames) == 0 {
			kids = append(kids, svgChild{
				tag: tag, id: attrID(attrs),
				start: m[0], tagEnd: m[1], contentEnd: m[1],
			})
			idx = len(kids) - 1
		}
		// 自闭合 <path .../> 的斜杠被属性串吞掉了，只能按后缀识别
		if !strings.HasSuffix(strings.TrimRight(attrs, " \t\r\n"), "/") {
			frames = append(frames, idx)
		}
	}
	return kids, true
}

// renderVariant 以本体原图为底生成一份状态副本。
// 每条副本都先点亮 SVG_base（存在才写），再按 on/off 切约定图层：
//
//	on  —— 图层必须存在，设 block；任一个缺失就返回 false，不写半成品文件；
//	off —— 图层存在就设 none。
//
// 本体其余图层一律不动，一个 display 都不写，源画面由美术决定。
func renderVariant(svg string, v svgVariant) (string, bool) {
	edits := make([]svgEdit, 0, 3)

	// SVG_base 是四份副本的公共底盘：源文件里它可能是 display:none 的，
	// 停止/正常/运行/报警都必须让它显形，否则副本会缺一块本体。
	for _, m := range baseLayerRe.FindAllStringSubmatchIndex(svg, -1) {
		edits = append(edits, svgEdit{start: m[0], end: m[1], value: dispBlock})
	}

	collect := func(ids []string, value string, must bool) bool {
		for _, id := range ids {
			re := layerRe(id)
			if re == nil {
				continue
			}
			ms := re.FindAllStringSubmatchIndex(svg, -1)
			if must && len(ms) == 0 {
				return false
			}
			for _, m := range ms {
				edits = append(edits, svgEdit{start: m[0], end: m[1], value: value})
			}
		}
		return true
	}

	if !collect(v.on, dispBlock, true) {
		return svg, false
	}
	_ = collect(v.off, dispNone, false)

	// 必须按下标从大到小改写：前一处替换会改变串长，后面的下标就全错位了。
	sort.Slice(edits, func(i, j int) bool { return edits[i].start > edits[j].start })
	out := svg
	for _, e := range edits {
		out = setDisplayInRange(out, e.start, e.end, e.value)
	}
	return out, true
}

// containsAny 判断位置是否落在该元素的子树内（只比较开始标签位置）。
func containsAny(k svgChild, positions []int) bool {
	for _, p := range positions {
		if p > k.start && p < k.contentEnd {
			return true
		}
	}
	return false
}

// hasLayerConvention 判断 SVG 里是否存在 SVG_ani / SVG_alert。
// 只用于统计和告警：缺这两个图层时 -运行.svg / -报警.svg 生成不出来，
// 但 -停止.svg / -正常.svg 一定会产出。
func hasLayerConvention(svg string) bool {
	for _, ls := range layerSpecs {
		if ls.re != nil && ls.re.MatchString(svg) {
			return true
		}
	}
	return false
}

// setDisplayInRange 改写 svg[start:end] 这个开始标签的 display，返回新的整串 SVG。
// 一律写进内联 style：内联样式优先级高于 <style> 里的 CSS 规则和 display 表现属性，
// 只改表现属性的话，导出文件里 #SVG_alert{display:none} 这类样式照样会赢。
func setDisplayInRange(svg string, start, end int, value string) string {
	if start < 0 || end > len(svg) || start >= end {
		return svg
	}
	tag := svg[start:end]
	m := tagHeadRe.FindStringSubmatchIndex(tag)
	if m == nil || len(m) < 4 || m[2] < 0 {
		return svg
	}
	attrs := setDisplayInAttrs(tag[m[2]:m[3]], value)
	return svg[:start] + tag[:m[2]] + attrs + tag[m[3]:] + svg[end:]
}

// setDisplayInAttrs 在开始标签的属性串里设定 display。
func setDisplayInAttrs(attrs, value string) string {
	rest, css := collectStyles(attrs)
	rest = displayAttrRe.ReplaceAllString(rest, "")
	return appendStyle(rest, setStyleDisplay(css, value))
}

func appendStyle(attrs, css string) string {
	trimmed := strings.TrimRight(attrs, " \t\r\n")
	slash := ""
	if strings.HasSuffix(trimmed, "/") {
		slash = " /"
		trimmed = strings.TrimRight(strings.TrimSuffix(trimmed, "/"), " \t\r\n")
	}
	return trimmed + ` style="` + css + `"` + slash
}

func collectStyles(attrs string) (rest, css string) {
	var b strings.Builder
	for _, m := range styleAttrRe.FindAllStringSubmatchIndex(attrs, -1) {
		for g := 2; g+1 < len(m); g += 2 { // 三个分支只有命中的那个起始下标非负
			if m[g] >= 0 {
				b.WriteString(attrs[m[g]:m[g+1]])
				b.WriteByte(';')
				break
			}
		}
	}
	return styleAttrRe.ReplaceAllString(attrs, ""), b.String()
}

// setStyleDisplay 重写 style 值里的 display 声明，其余声明原样保留。
// 按分号拆开重组，比整段替换更稳：既能吃掉 display:none，
// 又不会把 fill:red;display:none 里的前一条声明一起删掉。
func setStyleDisplay(style, value string) string {
	var kept []string
	for _, decl := range strings.Split(style, ";") {
		decl = strings.TrimSpace(decl)
		if decl == "" {
			continue
		}
		i := strings.IndexByte(decl, ':')
		if i < 0 {
			continue // 没有值的残句，留着只会拼出非法 CSS
		}
		name := strings.TrimSpace(decl[:i])
		if strings.EqualFold(name, "display") {
			continue
		}
		kept = append(kept, name+decl[i:])
	}
	if len(kept) == 0 {
		return "display:" + value
	}
	return "display:" + value + ";" + strings.Join(kept, ";")
}

// startTagRe 匹配一个开始标签：group1 是标签名之后的完整属性串。
// 引号内的内容整体吃掉，所以属性值里带 > 也不会截断；
// 与 layerTagPattern 不同，这里要覆盖所有标签，不只约定的那几个图层。
var startTagRe = regexp.MustCompile(`(?s)<[A-Za-z][\w:.-]*((?:[^>"']|"[^"]*"|'[^']*')*)>`)

// normalizeStyleAttrs 合并同一个开始标签上重复出现的 style，只留一条。
// 美术导出的源文件常有 <g class="xx" id="yy" style=... style=...> 这种写法，
// 旧平台按 HTML 容错解析看不出来，严格 XML 解析会报 "Attribute style redefined"
// 直接停止渲染。原图是直接落盘的，脏数据会连带污染所有状态副本，
// 所以必须在写盘前整体洗一遍。
func normalizeStyleAttrs(svg string) string {
	return startTagRe.ReplaceAllStringFunc(svg, func(tag string) string {
		m := startTagRe.FindStringSubmatchIndex(tag)
		if m == nil || len(m) < 4 || m[2] < 0 {
			return tag
		}
		attrs := tag[m[2]:m[3]]
		if !strings.Contains(strings.ToLower(attrs), "style") {
			return tag // 没有 style 的标签原样返回，避免无谓重写
		}
		rest, css := collectStyles(attrs)
		css = strings.Trim(css, "; \t\r\n")
		if css == "" {
			// 只有 style="" 这类空声明，摘掉就行，不用再补一个回去
			return tag[:m[2]] + rest + tag[m[3]:]
		}
		// 必须走 appendStyle：startTagRe 把自闭合的 "/" 也算进了属性串，
		// 手工拼接会把斜杠留在中间，写出 <stop offset="0"/ style="..."> 这种
		// 提前闭合的坏标签。appendStyle 会先把 "/" 摘掉、补完 style 再放回末尾。
		return tag[:m[2]] + appendStyle(rest, css) + tag[m[3]:]
	})
}

// ======================================================================
// 提取与落盘
// ======================================================================

// exportImagePool 提取并落盘 doc 里所有 imagePool 图片（本体图 + 状态副本），
// 同时重建 sceneImages。imgDir 必须与 ImagePrefix 对应，否则按 URL 访问不到文件。
// 落盘扩展名由解压后的内容决定：svg 存 .svg 并生成四份状态副本；png/gif 等位图
// 存真实类型，因为切不了约定图层，一律不生成副本。
func exportImagePool(doc interface{}, imgDir string) extractStat {
	sceneImages = make(map[string]sceneImage)

	stat := extractStat{}
	pool := make(map[string]string)
	stat.nonString = collectAllImagePool(doc, pool)
	stat.total = len(pool)
	if stat.total == 0 {
		return stat
	}

	if err := os.MkdirAll(imgDir, 0755); err != nil {
		exitf("创建图片目录失败: %v", err)
	}
	failDir := failSampleDir(imgDir)

	// 按 key 排序遍历，同一份输入的文件生成顺序稳定，便于两次转换做 diff
	for _, key := range sortedKeys(pool) {
		data, err := decompressImage(pool[key])
		if err != nil {
			fmt.Fprintf(os.Stderr, "WARN: [%s] 图片解压失败: %v\n", key, err)
			saveFailSample(failDir, key, pool[key])
			stat.failed++
			continue
		}

		// 类型只认内容头，不认 key 名后缀：key 叫 xxx.png 的可能是 svg，
		// 叫 md5 的也可能是 png，只有解开后的魔数不会骗人。
		ext := imageExt(data)
		isSVG := ext == extSVG
		if !isSVG {
			label := ext
			if label == "" {
				label = "未知类型"
			}
			stat.notSVG++
			fmt.Printf("INFO: [%s] 内容不是 SVG（%s），按真实类型落盘，前 80 字符: %q\n",
				key, label, truncate(data, 80))
		}

		// svg 先合并同一标签上的重复 style，保证本体图和所有副本都是合法 XML
		if isSVG {
			data = normalizeStyleAttrs(data)
		}

		name, err := exportImageFile(imgDir, key, data)
		if err != nil {
			fmt.Fprintf(os.Stderr, "ERROR: [%s] 导出异常: %v\n", key, err)
			stat.failed++
			continue
		}
		stat.exported++

		// 关键是所有成功落盘的条目都一律登记进 sceneImages：漏登记等于图已落盘却查不到，
		// 没配状态参数的节点会全部回落「暂无数据.png」。
		si := sceneImage{url: ImagePrefix + "/" + name, variants: make(map[string]string)}
		if !isSVG {
			sceneImages[key] = si // 位图切不了图层，只有本体图可用
			continue
		}

		if !hasLayerConvention(data) {
			stat.noLayers++
			fmt.Printf("WARN: [%s] 未找到 %s/%s 图层，-运行.svg/-报警.svg 不会生成，对应状态回落本体图\n",
				key, layerIDAni, layerIDAlert)
		}

		// 停止/正常恒定产出；运行/报警缺约定图层时 renderVariant 返回 false，
		// 不写半成品文件，取图时由 stateCopyURL 回落本体图。
		stem := strings.TrimSuffix(name, extSVG)
		for _, v := range svgVariants {
			out, ok := renderVariant(data, v)
			if !ok {
				fmt.Printf("WARN: [%s] 缺少 %s 图层，未生成 %s-%s.svg，对应状态回落本体图\n",
					key, strings.Join(v.on, "/"), stem, v.suffix)
				continue
			}
			fName := variantFileName(stem, v.suffix)
			if err := os.WriteFile(filepath.Join(imgDir, fName), []byte(out), 0644); err != nil {
				fmt.Fprintf(os.Stderr, "ERROR: [%s] 写状态图 %s 失败: %v\n", key, fName, err)
				continue
			}
			si.variants[v.suffix] = ImagePrefix + "/" + fName
			stat.variants++
		}

		sceneImages[key] = si
	}
	return stat
}

// exportImageFile 以 imagePool 键名作为文件名写入 imgDir，扩展名取内容判定的真实类型。
// 返回落盘后的文件名；文件名同时是 URL 的路径末段，所以只在这里算一次，
// 避免「写盘名字」和「JSON 里引用的名字」出现两套清洗规则。
func exportImageFile(imgDir, key, data string) (string, error) {
	name := sanitizeImageKey(key, imageExt(data))
	if name == "" {
		return "", fmt.Errorf("图片键名无法作为文件名: %q", key)
	}
	if err := os.WriteFile(filepath.Join(imgDir, name), []byte(data), 0644); err != nil {
		return "", err
	}
	return name, nil
}

// ======================================================================
// 解压
// ======================================================================

// decompressImage 按前缀特征逐层解开，直到拿到真实图片内容。
// 返回值可能是 svg 文本，也可能是 png/gif 二进制，类型由 imageExt 判定。
func decompressImage(s string) (string, error) {
	const maxHops = 10 // 防御异常数据导致死循环

	for i := 0; i < maxHops; i++ {
		// 1. 既不是 gzip 也不是 data URI，说明已是内容本身
		if !strings.HasPrefix(s, gzipB64Magic) && !strings.HasPrefix(s, "data:") {
			return s, nil
		}

		// 2. gzip + base64：解一层后继续循环判断
		if strings.HasPrefix(s, gzipB64Magic) {
			out, err := gunzipB64(s)
			if err != nil {
				return "", fmt.Errorf("第 %d 层 gunzip 失败: %w", i+1, err)
			}
			s = out
			continue
		}

		// 3. data URI：解成真实内容后再判断一层
		data, media, err := dataURLPayload(s)
		if err != nil {
			return "", fmt.Errorf("第 %d 层 data URI 解析失败: %w", i+1, err)
		}
		if ext := imageExt(data); ext != "" {
			if ext != extSVG {
				fmt.Printf("INFO: data URI 内是 %s 位图，按真实类型 %s 落盘\n", media, ext)
			}
			return data, nil
		}
		// 里面可能还套了一层 gzip
		if strings.HasPrefix(data, gzipB64Magic) {
			s = data
			continue
		}
		// 认不出类型：返回已解开的正文，至少不再带着 data: 前缀
		fmt.Printf("WARN: data URI 内容类型无法识别(media=%q)，按原文落盘: %q\n", media, truncate(data, 40))
		return data, nil
	}
	return s, fmt.Errorf("解压层数超过 %d，疑似循环包装", maxHops)
}

// gunzipB64 解开 base64 + gzip 两层包装，返回解压后的正文。
// base64 用宽松解码：老平台的数据里夹了换行与空格。
func gunzipB64(s string) (string, error) {
	raw, err := decodeBase64Loose(s)
	if err != nil {
		return "", fmt.Errorf("base64 解码失败: %w", err)
	}
	if len(raw) < 2 || raw[0] != 0x1f || raw[1] != 0x8b {
		return "", fmt.Errorf("base64 解开后不是 gzip 数据，头部: % x", raw)
	}
	out, err := gunzipText(raw)
	if err != nil {
		return "", fmt.Errorf("gunzip 失败: %w", err)
	}
	return out, nil
}

// gunzipText 解 gzip 文本。Go 的 gzip.Reader 自带多流支持，
// 连续多个 gzip member 会一次读全，无需像某些库那样手工拼接。
func gunzipText(raw []byte) (string, error) {
	zr, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		return "", err
	}
	defer zr.Close()
	b, err := io.ReadAll(zr)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// decodeBase64Loose 兼容带/不带 padding 两种写法。
func decodeBase64Loose(s string) ([]byte, error) {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == ' ' || c == '\t' || c == '\r' || c == '\n' {
			continue // Go 的 StdEncoding 不接受换行，Python 的 b64decode 会忽略
		}
		b.WriteByte(c)
	}
	t := b.String()

	out, err := base64.StdEncoding.DecodeString(t)
	if err == nil {
		return out, nil
	}
	if raw, rErr := base64.RawStdEncoding.DecodeString(t); rErr == nil {
		return raw, nil
	}
	return nil, err
}

// percentDecodeLoose 按 urllib.parse.unquote 的行为解百分号转义：
// 非法转义序列原样保留，不让整串失败。url.PathUnescape 会直接报错，不能用。
func percentDecodeLoose(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		if s[i] == '%' && i+2 < len(s) {
			hi, ok1 := hexVal(s[i+1])
			lo, ok2 := hexVal(s[i+2])
			if ok1 && ok2 {
				b.WriteByte(hi<<4 | lo)
				i += 3
				continue
			}
		}
		b.WriteByte(s[i])
		i++
	}
	return b.String()
}

func hexVal(c byte) (byte, bool) {
	switch {
	case c >= '0' && c <= '9':
		return c - '0', true
	case c >= 'a' && c <= 'f':
		return c - 'a' + 10, true
	case c >= 'A' && c <= 'F':
		return c - 'A' + 10, true
	}
	return 0, false
}

// ======================================================================
// 扫描与文件命名
// ======================================================================

// collectAllImagePool 递归遍历 JSON，收集所有 imagePool（键名 -> base64+gzip 数据）。
// 返回被跳过的非字符串条目数，返回值为累计值。
func collectAllImagePool(v interface{}, out map[string]string) int {
	skipped := 0
	switch node := v.(type) {
	case map[string]interface{}:
		if pool, ok := node[imagePoolKey]; ok {
			skipped += mergeImagePool(pool, out)
		}
		for _, child := range node {
			skipped += collectAllImagePool(child, out)
		}
	case []interface{}:
		for _, child := range node {
			skipped += collectAllImagePool(child, out)
		}
	}
	return skipped
}

// mergeImagePool 合并单个 imagePool，兼容「对象数组」与「对象」两种历史结构。
func mergeImagePool(pool interface{}, out map[string]string) int {
	skipped := 0
	visit := func(k string, v interface{}) {
		if s, ok := v.(string); ok {
			out[k] = s
			return
		}
		skipped++
	}
	switch p := pool.(type) {
	case []interface{}:
		for _, item := range p {
			for k, v := range obj(item) {
				visit(k, v)
			}
		}
	case map[string]interface{}:
		for k, v := range p {
			visit(k, v)
		}
	}
	return skipped
}

// sanitizeImageKey 清洗键名：剔除路径分隔符、非法字符与控制字符（防路径穿越），
// 已带图片扩展名的保留原名，其余统一补 .svg。
func sanitizeImageKey(key, ext string) string {
	var b strings.Builder
	for _, r := range strings.TrimSpace(key) {
		if r < 0x20 || strings.ContainsRune(`\/:*?"<>|`, r) {
			continue
		}
		b.WriteRune(r)
	}
	name := strings.Trim(b.String(), ". ")
	if name == "" {
		return ""
	}
	// 丢掉 key 自带的旧扩展名，统一由内容决定：md5 里本来没有点，
	// 带点的属于历史命名（如 xxx.png），留着只会误导类型。
	name = strings.TrimSuffix(name, filepath.Ext(name))
	if name == "" {
		return ""
	}
	switch ext {
	case extSVG, extPNG, extGIF, extJPG, extBMP, extWeb:
		return name + ext
	default:
		return name + ".bin"
	}
}

// variantFileName 状态副本文件名：<本体主干>-<状态名>.svg，即 md5-停止.svg。
// 复用 sanitizeImageKey 剔除非法字符，中文状态名不受影响。
func variantFileName(stem, suffix string) string {
	safe := strings.TrimSuffix(sanitizeImageKey(suffix, extSVG), extSVG) // "停止"
	if safe == "" {
		return stem + extSVG
	}
	return stem + "-" + safe + extSVG
}

// saveFailSample 解压失败的样本另存为 <主干>.raw，
// 用 .raw 而不是 .svg，免得复盘时又被浏览器当成图片。
func saveFailSample(failDir, key, raw string) {
	name := sanitizeImageKey(key, extSVG)
	if name == "" {
		return
	}
	if err := os.MkdirAll(failDir, 0755); err != nil {
		fmt.Printf("创建 %s 失败: %v\n", failDir, err)
		return
	}
	path := filepath.Join(failDir, trimFileExt(name)+".raw")
	if err := os.WriteFile(path, []byte(raw), 0644); err != nil {
		fmt.Printf("写入失败样本失败: %v\n", err)
		return
	}
	fmt.Printf("INFO: 失败样本已保存: %s\n", path)
}

// failSampleDir 失败样本目录：导出目录的同级 fail/（默认即 bascada/fail）。
func failSampleDir(imgDir string) string {
	return filepath.Join(filepath.Dir(filepath.Clean(imgDir)), failDirName)
}

// resolveImageDir 确定图片输出目录。
// 相对路径一律解析到 exe 目录下，不受 cwd 影响；
// Windows 下按 URL 习惯传入的 "/bascada/2d" 并非绝对路径，去掉首斜杠后同样按 exe 目录解析。
func resolveImageDir(dir string) string {
	if strings.TrimSpace(dir) == "" {
		return filepath.Join(appDir(), filepath.FromSlash(strings.TrimPrefix(ImagePrefix, "/")))
	}
	if !filepath.IsAbs(dir) && strings.HasPrefix(dir, "/") && !strings.HasPrefix(dir, "//") {
		fmt.Printf("WARN: --image-dir %q 在本机不是绝对路径，已按 exe 目录解析\n", dir)
		dir = strings.TrimPrefix(dir, "/")
	}
	if filepath.IsAbs(dir) {
		return filepath.Clean(dir)
	}
	return filepath.Join(appDir(), filepath.FromSlash(dir))
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

func head(b []byte, n int) []byte {
	if len(b) <= n {
		return b
	}
	return b[:n]
}
