package main

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

const ImagePrefix = "/bascada/2d"
const LineWidth = 4

const (
	TargetWidth  = 1290.0 // 输出画布固定宽
	TargetHeight = 650.0  // 输出画布固定高

	MinFont        = 1   // 字号随 gScale 同比例缩放，仅防止四舍五入到 0
	MaxFont        = 512 // 上限放宽，保证等比例不被裁头
	FontScaleFloor = 0.85
)

// 配置文件目录（相对可执行程序目录）
const configDir = "config"
const defaultImgName = "暂无数据.png"

const BacnetPrefix = "bacnet/BacnetIPNetwork/Device_54401/"

// modalDefaultName 弹窗里点位分组的固定名称
const modalDefaultName = "默认模块"

// ==================== 默认配置（仅首次生成配置文件时使用）====================

var defaultEnMap = map[string]string{
	"停止": "stop", "运行": "running", "正常": "normal", "故障": "fault",
	"到位": "done", "不到位": "unknown", "告警": "alarm",
	"待机": "standby", "开机": "running", "关机": "stopped",
	"制冷": "cooling", "制热": "heating", "热水": "hotwater",
}

var defaultColorToImgBase = map[string]string{
	"#862320": "红色",
	"#DA0F0F": "红色",
	"#0EE8FF": "浅蓝",
	"#72CCFF": "浅蓝",
	"#69D1F5": "浅蓝",
	"#12507B": "深蓝",
	"#167CFF": "深蓝",
	"#0098D9": "深蓝",
	"#E7F368": "浅黄",
	"#F39E68": "浅黄",
}

// colorNameToHex 编辑器 Line 模块用的实际线色，key 与 color_to_img_base.json 的颜色名对应。
// 静态贴图按「颜色名」出图，Line 图元只能写 hex，这里按同名颜色取一个配置里出现过的
// 代表值，保证流动线与静态线的观感一致。
var colorNameToHex = map[string]string{
	"深蓝": "#167CFF",
	"浅蓝": "#72CCFF",
	"红色": "#DA0F0F",
	"浅黄": "#FBE937",
}

// layerOrderConfig 图元渲染层级顺序（数组从底到顶，后面的渲染在上层）。
// 可选值：node = 设备图，link = 连线，text = TextNode / LableNode 文本。
// 未列出的图层会按默认相对顺序自动补在末尾，保证三类图元在任何配置下都不会漏处理。
type layerOrderConfig struct {
	LayerOrder []string `json:"layerOrder"`
}

// defaultLayerOrder 默认把连线放在设备图之上，避免连线被不透明的设备图整条遮住。
// 若某类画面希望设备压住连线，在页面上把数组改成 ["link", "node", "text"] 即可。
var defaultLayerOrder = layerOrderConfig{LayerOrder: []string{"link", "node", "text"}}

// ==================== 运行时配置（从 config 目录加载）====================
var enMap map[string]string
var colorToImgBase map[string]string
var layerOrderCfg layerOrderConfig

var idCounter int64

// 全局变换状态：等比缩放 + 居中偏移
var (
	gScale           = 1.0
	gOffsetX float64 = 0
	gOffsetY float64 = 0
	gCanvasW         = TargetWidth
	gCanvasH         = TargetHeight
)

type anchor struct {
	x, y float64
	ok   bool
}

// allPoints 存节点左上角，供 initTransform 计算构图基准；
// anchorCenters 存节点缩放后的中心，供连线端点使用。
var allPoints = make(map[string]anchor)
var anchorCenters = make(map[string]anchor)

type deviceRect struct {
	DeviceId                   string
	DeviceIdentifier           string
	OrigX, OrigY, OrigW, OrigH float64
}

var deviceRects []deviceRect

func runDevice() {
	// 加载配置文件
	loadConfigs()

	src := resolveInAppDir(sourceFileName)
	tpl := resolveInAppDir(templateFileName)
	out := resolveOutputPath(outputFileName)

	// 输入 / 模板文件缺失时给出明确提示
	ensureFileExists(src, "输入场景文件")
	ensureFileExists(tpl, "模板文件")

	sourceData, err := os.ReadFile(src)
	if err != nil {
		panic(err)
	}
	templateData, err := os.ReadFile(tpl)
	if err != nil {
		panic(err)
	}

	var source map[string]interface{}
	if err := json.Unmarshal(sourceData, &source); err != nil {
		panic(err)
	}
	var template map[string]interface{}
	if err := json.Unmarshal(templateData, &template); err != nil {
		panic(err)
	}

	// 把 imagePool 里的 SVG 连状态图层副本一起解压落盘，并登记 md5 -> URL。
	// 后面所有图元取图都按 node.md5Img 直接算文件名，不再查 device_image_map。
	// 必须在这里做：它同时重建 sceneImages，服务常驻时不能残留上一个画面的登记项。
	extractSceneImages(source)

	childs := source["childs"].([]interface{})
	scene := childs[0].(map[string]interface{})
	nodes := scene["childs"].([]interface{})

	collectAllPoints(nodes)
	initTransform(nodes, scene)

	option := template["option"].(map[string]interface{})
	pc := option["pc"].(map[string]interface{})
	bg := pc["bg"].(map[string]interface{})

	// 画布尺寸只写进 bg 的 width/height
	setCanvasSize(bg, gCanvasW, gCanvasH)

	newPc := map[string]interface{}{"bg": bg}
	sortArr := []string{"bg"}

	idCounter = time.Now().UnixNano() / 1e6

	for _, layer := range effectiveLayerOrder() {
		switch layer {
		case "link":
			for _, n := range nodes {
				node, ok := n.(map[string]interface{})
				if !ok {
					continue
				}
				switch getString(node, "elementType") {
				case "link":
					processSimpleLink(node, newPc, &sortArr)
				case "polylineLink":
					processPolylineLink(node, newPc, &sortArr)
				}
			}
		case "node":
			for _, n := range nodes {
				node, ok := n.(map[string]interface{})
				if !ok {
					continue
				}
				if getString(node, "elementType") == "node" {
					processNode(node, newPc, &sortArr)
				}
			}
		case "text":
			for _, n := range nodes {
				node, ok := n.(map[string]interface{})
				if !ok {
					continue
				}
				switch getString(node, "elementType") {
				case "TextNode":
					processTextNode(node, newPc, &sortArr)
				case "LableNode":
					processLableNode(node, newPc, &sortArr)
				}
			}
			// 设备名称统一在 text 层最后生成：设备图元都已先入 sort，
			// 名称文本一定压在最上层，不会再被后面设备的图片盖住
			for _, n := range nodes {
				node, ok := n.(map[string]interface{})
				if !ok || isAnchor(node) {
					continue
				}
				if getString(node, "elementType") != "node" {
					continue
				}
				left, top, width, height, rotate := nodeBox(node)
				appendNodeText(node, left, top, width, height, rotate, newPc, &sortArr)
			}
		}
	}

	newPc["sort"] = sortArr
	option["pc"] = newPc

	output, err := json.MarshalIndent(template, "", "  ")
	if err != nil {
		panic(err)
	}
	if err := os.WriteFile(out, output, 0644); err != nil {
		panic(err)
	}
	fmt.Println("转换完成，输出文件：" + out)
	fmt.Printf("画布尺寸：%dx%d  scale=%.4f  offset=(%.1f, %.1f)\n",
		int(math.Round(gCanvasW)), int(math.Round(gCanvasH)), gScale, gOffsetX, gOffsetY)
}

// effectiveLayerOrder 校验 layer_order.json：只接受 link / node / text，
// 忽略未知项并按首次出现去重；缺失的图层按默认相对顺序补在末尾，
// 无论用户怎么填，设备、连线、文本三类图元都不会漏画。
func effectiveLayerOrder() []string {
	valid := map[string]bool{"link": true, "node": true, "text": true}
	seen := make(map[string]bool, 3)
	out := make([]string, 0, 3)
	for _, v := range layerOrderCfg.LayerOrder {
		l := strings.ToLower(strings.TrimSpace(v))
		if !valid[l] || seen[l] {
			continue
		}
		seen[l] = true
		out = append(out, l)
	}
	for _, l := range []string{"link", "node", "text"} {
		if !seen[l] {
			out = append(out, l)
		}
	}
	return out
}

// mustLoadJSON 从文件加载 JSON；文件不存在时先把默认值写出来，再加载
func mustLoadJSON(path string, target interface{}, defaults interface{}) {
	if _, err := os.Stat(path); os.IsNotExist(err) && defaults != nil {
		out, mErr := json.MarshalIndent(defaults, "", "  ")
		if mErr != nil {
			panic(mErr)
		}
		if mkErr := os.MkdirAll(filepath.Dir(path), 0755); mkErr != nil {
			panic(mkErr)
		}
		if wErr := os.WriteFile(path, out, 0644); wErr != nil {
			panic(wErr)
		}
		fmt.Println("已生成默认配置文件：" + path)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		panic(err)
	}
	if err := json.Unmarshal(data, target); err != nil {
		panic(fmt.Errorf("解析配置文件 %s 失败: %w", path, err))
	}
}

func loadConfigs() {
	cfgBase := configDirPath()
	for _, s := range configSpecs() {
		mustLoadJSON(filepath.Join(cfgBase, s.File), s.Target, s.Defaults)
		if s.Reload != nil {
			s.Reload()
		}
	}
}

func collectAllPoints(nodes []interface{}) {
	allPoints = make(map[string]anchor)
	anchorCenters = make(map[string]anchor)
	for _, n := range nodes {
		nd, ok := n.(map[string]interface{})
		if !ok {
			continue
		}
		id := getString(nd, "id")
		if id == "" {
			continue
		}
		x, y := getFloat(nd, "x"), getFloat(nd, "y")
		allPoints[id] = anchor{x: x, y: y, ok: true}
		// 连线端点在锚点小方块（8x8、alpha=0）的中心，不是左上角
		w, h := nodeDisplaySize(nd)
		anchorCenters[id] = anchor{x: x + w/2, y: y + h/2, ok: true}
	}
}

// nodeScale 节点自身缩放（NZ 里设备常以 0.5 摆放），缺失或非法按 1 处理。
func nodeScale(node map[string]interface{}) (sx, sy float64) {
	sx = getFloat(node, "scaleX")
	sy = getFloat(node, "scaleY")
	if sx <= 0 {
		sx = 1
	}
	if sy <= 0 {
		sy = 1
	}
	return
}

// nodeDisplaySize 节点缩放后的实际显示宽高
func nodeDisplaySize(node map[string]interface{}) (w, h float64) {
	sx, sy := nodeScale(node)
	return getFloat(node, "width") * sx, getFloat(node, "height") * sy
}

// scaledTextFont 文本字号：源字号 × 节点纵向缩放 × 画布缩放。
// 文本都有固定框，这里严格等比，不套 FontScaleFloor，避免字比框大。
func scaledTextFont(node map[string]interface{}, base float64) int {
	v := base
	s := strings.TrimSuffix(strings.TrimSpace(getString(node, "fontSize")), "px")
	if f, err := strconv.ParseFloat(s, 64); err == nil && f > 0 {
		v = f
	}
	_, sy := nodeScale(node)
	n := int(math.Round(v * sy * gScale))
	if n < MinFont {
		n = MinFont
	}
	if n > MaxFont {
		n = MaxFont
	}
	return n
}

// nodeBox 设备图元最终框：节点缩放 + 画布缩放 + 原框中心定位
func nodeBox(node map[string]interface{}) (left, top, width, height, rotate int) {
	x := getFloat(node, "x")
	y := getFloat(node, "y")
	ow := getFloat(node, "width")
	oh := getFloat(node, "height")
	dw, dh := nodeDisplaySize(node)

	nw, nh := dw*gScale, dh*gScale
	ncx, ncy := transformPoint(x+ow/2, y+oh/2)

	left = int(math.Round(ncx - nw/2))
	top = int(math.Round(ncy - nh/2))
	width = int(math.Round(nw))
	height = int(math.Round(nh))
	rotate = int(math.Round(getFloat(node, "rotate")))
	return
}

// initTransform 计算等比缩放与居中偏移。
// 基准优先取源场景画布尺寸（scene.width/height）：设备、连线、文本都按
// 「整张画布 → 1290×650」的同一映射变换，相对位置和留白与背景底图、NZ
// 原稿构图严格一致；只有源文件没写画布尺寸（或非法）时，才回落到所有节点
// 左上角坐标的包围盒。超出源画布范围的内容会被裁切，与原稿行为一致。
func initTransform(nodes []interface{}, scene map[string]interface{}) {
	var contentW, contentH, minX, minY float64

	if w, h, ok := sceneCanvasSize(scene); ok {
		contentW, contentH = w, h
		minX, minY = 0, 0
	} else {
		minX, minY = math.Inf(1), math.Inf(1)
		maxX, maxY := math.Inf(-1), math.Inf(-1)
		for _, p := range allPoints {
			if p.x < minX {
				minX = p.x
			}
			if p.x > maxX {
				maxX = p.x
			}
			if p.y < minY {
				minY = p.y
			}
			if p.y > maxY {
				maxY = p.y
			}
		}
		if math.IsInf(minX, 1) {
			minX, minY, maxX, maxY = 0, 0, TargetWidth, TargetHeight
		}
		contentW = maxX - minX
		contentH = maxY - minY
	}

	if contentW <= 0 {
		contentW = 1
	}
	if contentH <= 0 {
		contentH = 1
	}

	gCanvasW = TargetWidth
	gCanvasH = TargetHeight

	scaleW := gCanvasW / contentW
	scaleH := gCanvasH / contentH
	gScale = math.Min(scaleW, scaleH)

	gOffsetX = (gCanvasW-contentW*gScale)/2 - minX*gScale
	gOffsetY = (gCanvasH-contentH*gScale)/2 - minY*gScale

	deviceRects = []deviceRect{}
	for _, n := range nodes {
		node, ok := n.(map[string]interface{})
		if !ok {
			continue
		}
		if getString(node, "elementType") != "node" || isAnchor(node) {
			continue
		}
		deviceRects = append(deviceRects, deviceRect{
			DeviceId:         getString(node, "deviceId"),
			DeviceIdentifier: getString(node, "deviceIdentifier"),
			OrigX:            getFloat(node, "x"),
			OrigY:            getFloat(node, "y"),
			OrigW:            getFloat(node, "width"),
			OrigH:            getFloat(node, "height"),
		})
	}
}

// sceneCanvasSize 取源场景的画布宽高并判断是否有效（两者都为正数）。
// initTransform 以它为缩放基准；兼容 1290、"1290"、"1290px" 三种写法。
// 取不到时返回 false，由调用方回落到节点坐标包围盒
func sceneCanvasSize(scene map[string]interface{}) (float64, float64, bool) {
	w, h := sceneSizeField(scene, "width"), sceneSizeField(scene, "height")
	return w, h, w > 0 && h > 0
}

// sceneSizeField 兼容 1290、"1290"、"1290px" 三种写法；取不到或不是正数返回 0。
func sceneSizeField(m map[string]interface{}, key string) float64 {
	if v := getFloat(m, key); v > 0 {
		return v
	}
	s := strings.TrimSuffix(strings.TrimSpace(getString(m, key)), "px")
	if f, err := strconv.ParseFloat(s, 64); err == nil {
		return f
	}
	return 0
}

// setCanvasSize 把画布宽高写进 bg。
// 模板里 bg.width / bg.height 是字符串，前端两种都吃，
// 这里按字段原本的类型写回，不改变原有类型
func setCanvasSize(fields map[string]interface{}, w, h float64) {
	fields["width"] = sizeLike(fields["width"], w)
	fields["height"] = sizeLike(fields["height"], h)
}

func sizeLike(old interface{}, v float64) interface{} {
	if _, ok := old.(string); ok {
		return strconv.Itoa(int(math.Round(v)))
	}
	return int(math.Round(v))
}

func transformPoint(x, y float64) (float64, float64) {
	return x*gScale + gOffsetX, y*gScale + gOffsetY
}

// transformCoord 用于文本节点：位置按中心缩放，宽高按节点缩放后的比例缩放
func transformCoord(node map[string]interface{}) (left, top, width, height, rotate int) {
	x := getFloat(node, "x")
	y := getFloat(node, "y")
	ow := getFloat(node, "width")
	oh := getFloat(node, "height")
	r := getFloat(node, "rotate")

	w, h := nodeDisplaySize(node)

	cx := x + ow/2
	cy := y + oh/2
	ncx, ncy := transformPoint(cx, cy)

	nw := w * gScale
	nh := h * gScale

	left = int(math.Round(ncx - nw/2))
	top = int(math.Round(ncy - nh/2))
	width = int(math.Round(nw))
	height = int(math.Round(nh))
	rotate = int(math.Round(r))
	return
}

// scaledFont 字号随画布等比联动：图缩小字也缩，图放大字也放大，
// 再夹进 [MinFont, MaxFont]，避免小图糊成一片、大图把文本框撑破。
// 必须在 initTransform 之后调用，它读的是全局 gScale。
func scaledFont(base float64) int {
	s := gScale
	if s < FontScaleFloor {
		s = FontScaleFloor
	}
	v := int(math.Round(base * s))
	if v < MinFont {
		v = MinFont
	}
	if v > MaxFont {
		v = MaxFont
	}
	return v
}

func isAnchor(node map[string]interface{}) bool {
	if getString(node, "md5Img") != "" {
		return false
	}
	return true
}

func processNode(node map[string]interface{}, pc map[string]interface{}, sortArr *[]string) {
	if isAnchor(node) {
		return
	}

	// isAnchor 已保证 md5Img 非空，这里取不到只可能是 imagePool 里没这条数据、
	// 解压失败，或原图不含 SVG_base/SVG_ani/SVG_alert 三层约定。
	srcImg := sourceImage(node)

	deviceIdentifier := getString(node, "deviceIdentifier")

	// 节点缩放（scaleX/scaleY）+ 画布缩放 + 原框中心定位统一在 nodeBox 内完成
	left, top, width, height, rotate := nodeBox(node)
	//if rotate > 0 {
	//	rotate = 90
	//} else if rotate < 0 {
	//	rotate = -90
	//}

	var parsePointDataNum = 0
	onOffParam := getString(node, "onOffParam")
	faultParam := getString(node, "faultParam")
	var onOffPointData map[string]interface{}
	var faultPointData map[string]interface{}
	// 节点自身绑定的设备参数：不为空则该节点不是纯图片
	deviceParams := arr(node["deviceParams"])

	if onOffParam != "" && strings.Contains(onOffParam, "_") {
		parsePointDataNum++
		if deviceParam := findDeviceParam(node, onOffParam); deviceParam != nil {
			onOffPointData = buildPointData(deviceIdentifier, deviceParam)
		}
	}
	if faultParam != "" && strings.Contains(faultParam, "_") {
		parsePointDataNum++
		if deviceParam := findDeviceParam(node, faultParam); deviceParam != nil {
			faultPointData = buildPointData(deviceIdentifier, deviceParam)
		}
	}

	// 下面会不会真的生成 onOff 层，决定故障层常态用透明图还是本体图。
	// 用 onOffPointData 而不是 onOffParam 判断：配了点位却没匹配上时不产出图元，
	// 此时没有别层负责画本体，本体只能由故障层自己显示。
	hasOnOff := onOffPointData != nil

	if parsePointDataNum == 0 && len(deviceParams) == 0 {
		// 纯图片节点没有状态可切换，用「停止」副本（只看本体）
		id := nextID()
		pc[id] = newImageElem(id, left, top, width, height, rotate, srcImg.staticURL())
		*sortArr = append(*sortArr, id)
		return
	}

	// 其余情况生成的图元都是 Point + contentType=icon
	generated := false

	if onOffPointData != nil {
		id := nextID()
		if onOffPointData["valueType"] != "enum" {
			values := make([]map[string]interface{}, 0, 1)
			values = append(values, map[string]interface{}{
				"desc":  map[string]interface{}{"cn": "停止", "en": "stop"},
				"seqId": 0,
				"val":   0,
			})
			values = append(values, map[string]interface{}{
				"desc":  map[string]interface{}{"cn": "运行", "en": "running"},
				"seqId": 1,
				"val":   1,
			})
			onOffPointData["values"] = values
			onOffPointData["valueType"] = "enum"
		}

		elem := newPointElem(id, left, top, width, height, rotate, onOffPointData)
		if onOffPointData["valueType"] == "enum" {
			values := onOffPointData["values"].([]map[string]interface{})
			elem["series"] = buildSeries(values, "onOff", srcImg, hasOnOff)
		}
		attachDeviceParams(elem, node)
		pc[id] = elem
		*sortArr = append(*sortArr, id)
		generated = true
	}

	if faultPointData != nil {
		id := nextID()
		if faultPointData["valueType"] != "enum" {
			values := make([]map[string]interface{}, 0, 1)
			values = append(values, map[string]interface{}{
				"desc":  map[string]interface{}{"cn": "正常", "en": "normal"},
				"seqId": 0,
				"val":   0,
			})
			values = append(values, map[string]interface{}{
				"desc":  map[string]interface{}{"cn": "故障", "en": "fault"},
				"seqId": 1,
				"val":   1,
			})
			faultPointData["values"] = values
			faultPointData["valueType"] = "enum"
		}

		elem := newPointElem(id, left, top, width, height, rotate, faultPointData)
		if faultPointData["valueType"] == "enum" {
			values := faultPointData["values"].([]map[string]interface{})
			elem["series"] = buildSeries(values, "fault", srcImg, hasOnOff)
		}
		if parsePointDataNum == 2 {
			deviceName := faultPointData["deviceName"].(string)
			pointName := faultPointData["pointName"].(string)
			elem["dynamicVisible"] = map[string]interface{}{
				"dataType":   "exp",
				"expression": "#1" + deviceName + "@" + pointName + "#1",
				"pointList": []map[string]interface{}{{
					"deviceName": deviceName,
					"enName":     pointName,
					"nid":        deviceName,
					"pointName":  pointName,
					"pointType":  1,
				}},
				"ruleList": []map[string]interface{}{{
					"expressionValue": "0",
					"id":              id,
					"visible":         false,
				}},
			}
		}
		attachDeviceParams(elem, node)
		pc[id] = elem
		*sortArr = append(*sortArr, id)
		generated = true
	}

	if !generated {
		id := nextID()
		elem := newImageElem(id, left, top, width, height, rotate, srcImg.staticURL())
		attachDeviceParams(elem, node)
		pc[id] = elem
		*sortArr = append(*sortArr, id)
	}
}

// appendNodeText 设备节点 text 非空时，在节点正下方追加一个文本图元显示名称
func appendNodeText(node map[string]interface{}, left, top, width, height, rotate int, pc map[string]interface{}, sortArr *[]string) {
	content := textWithUnit(node)
	if content == "" {
		return
	}
	fontSizeVal := scaledTextFont(node, 10)
	// 文本高度按字号行高取，避免沿用设备图高度导致文字垂直居中偏下
	textHeight := int(math.Round(float64(fontSizeVal) * 1.5))
	id := nextID()
	elem := newTextElem(id, left, top+height, width, textHeight, rotate, content, fontSizeVal)
	applyTextStyle(elem, node)
	pc[id] = elem
	*sortArr = append(*sortArr, id)
}

// textWithUnit 源文本 + 单位，如 "31.0" + "℃" -> "31.0℃"
func textWithUnit(node map[string]interface{}) string {
	content := strings.TrimSpace(getString(node, "text"))
	if content == "" {
		return ""
	}
	if unit := strings.TrimSpace(getString(node, "unit")); unit != "" && !strings.HasSuffix(content, unit) {
		content += unit
	}
	return content
}

// applyTextStyle 把源节点字体颜色/粗细/对齐方式套到 Text 图元上
func applyTextStyle(elem map[string]interface{}, node map[string]interface{}) {
	if c := rgbToHex(getString(node, "fontColor")); c != "" {
		elem["color"] = c
	}
	elem["fontWeight"] = normalizeFontWeight(getString(node, "fontWeight"))
	elem["textAlign"] = textAlignOf(node)
}

// rgbToHex "18, 80, 123" -> "#12507B"；无法识别返回 ""
func rgbToHex(s string) string {
	key := toRgbKey(s)
	if key == "" {
		return ""
	}
	parts := strings.Split(key, ",")
	if len(parts) != 3 {
		return ""
	}
	r, _ := strconv.Atoi(parts[0])
	g, _ := strconv.Atoi(parts[1])
	b, _ := strconv.Atoi(parts[2])
	return fmt.Sprintf("#%02X%02X%02X", r, g, b)
}

// normalizeFontWeight 源里的 "700"/"bold" 统一成图元的 "bold"/"normal"
func normalizeFontWeight(w string) string {
	switch strings.ToLower(strings.TrimSpace(w)) {
	case "bold", "bolder":
		return "bold"
	}
	if n, err := strconv.Atoi(strings.TrimSpace(w)); err == nil && n >= 600 {
		return "bold"
	}
	return "normal"
}

// textAlignOf 源 textPosition -> 图元 textAlign
func textAlignOf(node map[string]interface{}) string {
	switch getString(node, "textPosition") {
	case "Top_Center", "Middle_Center", "Bottom_Center":
		return "center"
	case "Top_Right", "Middle_Right", "Bottom_Right":
		return "right"
	}
	return "left"
}

// attachDeviceParams 节点 deviceParams 不为空时，给生成的图元补充占位属性
func attachDeviceParams(elem map[string]interface{}, node map[string]interface{}) {
	deviceParams := arr(node["deviceParams"])
	if len(deviceParams) == 0 {
		return
	}
	deviceIdentifier := getString(node, "deviceIdentifier")

	list := make([]map[string]interface{}, 0, len(deviceParams))
	for i, p := range deviceParams {
		pm, ok := p.(map[string]interface{})
		if !ok || len(pm) == 0 {
			// [null]、[{}] 这类脏数据：len(deviceParams) 判非空但取不出点位
			continue
		}
		pointName := getString(pm, "deviceParam")
		if pointName == "" {
			continue
		}

		displayForm := getString(pm, "displayForm")

		// 源里 deviceParamEn / nameEn 常是空串，逐级回落点位英文名
		nameEn := getString(pm, "deviceParamEn")
		if nameEn == "" {
			nameEn = getString(pm, "nameEn")
		}
		if nameEn == "" {
			nameEn = pointName
		}

		item := map[string]interface{}{
			"binding":    fmt.Sprintf("%s%s_%s", BacnetPrefix, deviceIdentifier, pointName),
			"deviceName": deviceIdentifier,
			"id":         shortID(),
			"key":        fmt.Sprintf("chooseTable_%s_%s", deviceIdentifier, pointName),
			"moId":       "",
			"name":       pointName,
			"nameCn":     getString(pm, "deviceParamCn"),
			"nameEn":     nameEn,
			"nid":        pointName,
			"permission": "ro",
			"pointType":  "1",
			"props":      pointName,
			"seq":        i,
			"tags":       nil,
			"unit":       getString(pm, "unit"),
			"value":      nil,
			"valueType":  mapDataType(getString(pm, "dataType")),
		}

		switch displayForm {
		case "SWITCH":
			item["permission"] = "rw"
			item["value"] = parseVal(getString(pm, "value"))
			item["valueType"] = "enum"
		}

		// 有枚举定义才带 values；valueType 保持 dataType 的映射结果，
		// 不像 buildPointData 那样强制改成 "enum"（目标结构里 boolean 也能带 values）
		if enumVals, ok := pm["enumValues"].([]interface{}); ok && len(enumVals) > 0 {
			values := make([]map[string]interface{}, 0, len(enumVals))
			for _, ev := range enumVals {
				evm, _ := ev.(map[string]interface{})
				val := getString(evm, "k")
				desc := getString(evm, "v")
				values = append(values, map[string]interface{}{
					"desc":  map[string]interface{}{"cn": desc, "en": enMap[desc]},
					"seqId": parseVal(val),
					"val":   parseVal(val),
				})
			}
			item["values"] = values
		}

		list = append(list, item)
	}
	if len(list) == 0 {
		return
	}

	elem["modalDataList"] = []map[string]interface{}{{
		"id":   shortID(),
		"list": list,
		"name": modalDefaultName,
	}}
	elem["modalName"] = "弹窗"
	elem["modalTrigger"] = "click"
}

func newPointElem(id string, left, top, width, height, rotate int, pointData map[string]interface{}) map[string]interface{} {
	fontSize := strconv.Itoa(scaledFont(14))
	return map[string]interface{}{
		"id":                 id,
		"value":              "Point",
		"contentType":        []string{"icon"},
		"left":               left,
		"top":                top,
		"width":              width,
		"height":             height,
		"rotate":             rotate,
		"right":              0,
		"bottom":             0,
		"parentId":           0,
		"isModules":          true,
		"stateBg":            "false",
		"labelColor":         "#5b8ff9",
		"labelFontSize":      fontSize,
		"labelFontWeight":    "normal",
		"labelLetterSpacing": 0,
		"labelLineHeight":    1.2,
		"letterSpacing":      0,
		"lineHeight":         1.2,
		"color":              "#1c1a27",
		"fontSize":           fontSize,
		"fontWeight":         "normal",
		"iconPosition":       "top",
		"wrap":               "false",
		"pointData":          pointData,
	}
}

func newImageElem(id string, left, top, width, height, rotate int, imgURL string) map[string]interface{} {
	if imgURL == "" {
		imgURL = ImagePrefix + "/" + defaultImgName
	}
	return map[string]interface{}{
		"bgColor":   "rgba(0,0,0,0)",
		"bgLayout":  "contain",
		"bottom":    0,
		"height":    height,
		"id":        id,
		"image":     map[string]interface{}{"url": imgURL},
		"isCopy":    true,
		"isModules": true,
		"left":      left,
		"parentId":  0,
		"right":     0,
		"rotate":    rotate,
		"top":       top,
		"value":     "Image",
		"width":     width,
	}
}

func shortID() string {
	idCounter++
	return "m" + strconv.FormatInt(idCounter, 36)
}

func findDeviceParam(node map[string]interface{}, identifier string) map[string]interface{} {
	deviceParams, ok := node["deviceParams"].([]interface{})
	if !ok {
		return nil
	}
	for _, param := range deviceParams {
		pm, ok := param.(map[string]interface{})
		if !ok {
			continue
		}
		if getString(pm, "identifier") == identifier {
			return pm
		}
	}
	return nil
}

func processTextNode(node map[string]interface{}, pc map[string]interface{}, sortArr *[]string) {
	left, top, width, height, rotate := transformCoord(node)

	// 字号读源 fontSize，随画布等比缩放
	fontSizeVal := scaledTextFont(node, 10)
	valueFontSizeVal := fontSizeVal
	labelFontSizeVal := scaledTextFont(node, 10)
	id := nextID()

	deviceParams, ok := node["deviceParams"].([]interface{})
	if !ok || len(deviceParams) == 0 {
		// 纯文本，没有绑定任何点位
		content := textWithUnit(node)
		elem := map[string]interface{}{
			"width":         width,
			"height":        height,
			"textType":      "",
			"fontSize":      fontSizeVal,
			"fontFamily":    "",
			"color":         "#1c1a27",
			"textAlign":     "left",
			"itemsCenter":   false,
			"fontWeight":    "normal",
			"lineHeight":    1.2,
			"letterSpacing": 0,
			"bgColor":       "rgba(0,0,0,0)",
			"borderType":    "solid",
			"borderWidth":   0,
			"borderColor":   "#fff",
			"borderRadius":  "5",
			"modalName":     "弹窗",
			"modalTrigger":  "click",
			"value":         "Text",
			"isModules":     true,
			"left":          left,
			"top":           top,
			"right":         0,
			"bottom":        0,
			"parentId":      0,
			"id":            id,
			"content":       content,
			"rotate":        rotate,
		}
		applyTextStyle(elem, node)
		pc[id] = elem
		*sortArr = append(*sortArr, id)
	} else {
		pointData := buildTextPointData(node, deviceParams)
		if pointData["name"] == "" {
			fontSizeVal = 0
		}
		elem := map[string]interface{}{
			"id":            id,
			"value":         "Point",
			"contentType":   []string{"text"},
			"left":          left,
			"top":           top,
			"width":         width,
			"height":        height,
			"rotate":        rotate,
			"right":         0,
			"bottom":        0,
			"parentId":      0,
			"isModules":     true,
			"pointData":     pointData,
			"stateBg":       "true",
			"valueFontSize": valueFontSizeVal,
			"color":         "#1c1a27",
			"fontSize":      fontSizeVal,
			"fontWeight":    "normal",
			"labelColor":    "#536282",
			"labelFontSize": labelFontSizeVal,
			"dataFontSize":  fontSizeVal,
			"wrap":          "false",
		}
		applyTextStyle(elem, node)

		if pointData["valueType"] == "enum" {
			values := pointData["values"].([]map[string]interface{})
			elem["series"] = buildTextSeries(values)
		}
		pc[id] = elem
		*sortArr = append(*sortArr, id)
	}
}

func processLableNode(node map[string]interface{}, pc map[string]interface{}, sortArr *[]string) {
	left, top, width, height, rotate := transformCoord(node)

	fontSizeVal := scaledTextFont(node, 10)
	id := nextID()
	content := textWithUnit(node)
	elem := newTextElem(id, left, top, width, height, rotate, content, fontSizeVal)
	applyTextStyle(elem, node)
	pc[id] = elem
	*sortArr = append(*sortArr, id)
}

// newTextElem 构造文本（Text）图元，LableNode 与设备节点下方名称共用
func newTextElem(id string, left, top, width, height, rotate int, content string, fontSizeVal int) map[string]interface{} {
	return map[string]interface{}{
		"width":         width,
		"height":        height,
		"textType":      "",
		"fontSize":      fontSizeVal,
		"fontFamily":    "",
		"color":         "#1c1a27",
		"textAlign":     "left",
		"itemsCenter":   false,
		"fontWeight":    "normal",
		"lineHeight":    1.2,
		"letterSpacing": 0,
		"bgColor":       "rgba(0,0,0,0)",
		"borderType":    "solid",
		"borderWidth":   0,
		"borderColor":   "#fff",
		"borderRadius":  "5",
		"modalName":     "弹窗",
		"modalTrigger":  "click",
		"value":         "Text",
		"isModules":     true,
		"left":          left,
		"top":           top,
		"right":         0,
		"bottom":        0,
		"parentId":      0,
		"id":            id,
		"content":       content,
		"rotate":        rotate,
	}
}

// rawLineWidth 源 lineWidth 原值：兼容 6 / "6" / "6px" 三种写法，缺失或非法返回 0。
func rawLineWidth(node map[string]interface{}) float64 {
	if v := getFloat(node, "lineWidth"); v > 0 {
		return v
	}
	s := strings.TrimSuffix(strings.TrimSpace(getString(node, "lineWidth")), "px")
	if f, err := strconv.ParseFloat(s, 64); err == nil && f > 0 {
		return f
	}
	return 0
}

// nodeLineWidth 计算静态线贴图的渲染宽度：线宽不参与 gScale 缩放。
// 取节点 lineWidth 属性，>=4 钳为 4，<4 用其原值，缺失/非法回落默认 LineWidth(4)。
func nodeLineWidth(node map[string]interface{}) int {
	v := rawLineWidth(node)
	if v <= 0 {
		return LineWidth
	}
	// 大于等于 4 用 4，小于 4 用 lineWidth 属性值本身（不随画布缩放）
	if v >= LineWidth {
		return LineWidth
	}
	if w := int(math.Round(v)); w > 0 {
		return w
	}
	return 1
}

// flowLineWidth 流动 Line 图元的线宽：源 lineWidth × 画布缩放 gScale，
// 避免固定值在缩小的画布上显得过粗；缺失/非法按默认 LineWidth 参与缩放，四舍五入后至少 1。
func flowLineWidth(node map[string]interface{}) int {
	v := rawLineWidth(node)
	if v <= 0 {
		v = LineWidth
	}
	if w := int(math.Round(v * gScale)); w > 0 {
		return w
	}
	return 1
}

// isFlowLine 判断连线是否要生成可流动的 Line 图元：
// flowType 未写、为空或等于 none（大小写、首尾空格不敏感）时保持原有静态贴图逻辑，
// 只有明确写了非 none 的值才改用 Line 图元。
func isFlowLine(node map[string]interface{}) bool {
	v, ok := node["flowType"]
	if !ok || v == nil {
		return false
	}
	ft := strings.TrimSpace(fmt.Sprint(v))
	if ft == "" {
		return false
	}
	return !strings.EqualFold(ft, "none")
}

// isFlowReverse 判断节点 flowReverse 属性是否存在且为 true（兼容布尔与字符串两种写法）。
func isFlowReverse(node map[string]interface{}) bool {
	v, ok := node["flowReverse"]
	if !ok || v == nil {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(fmt.Sprint(v)), "true")
}

// processSimpleLink 直线：端点收集后逐段出图，画法由 flowType 决定。
func processSimpleLink(node map[string]interface{}, pc map[string]interface{}, sortArr *[]string) {
	emitLinkSegments(node, collectLinkCoords(node), pc, sortArr)
}

// processPolylineLink 折线：与直线共用端点收集与出图逻辑。
func processPolylineLink(node map[string]interface{}, pc map[string]interface{}, sortArr *[]string) {
	emitLinkSegments(node, collectLinkCoords(node), pc, sortArr)
}

// collectLinkCoords 汇总连线端点：起点锚点 → 折点 → 终点锚点，相邻重合点去重；
// 端点全部取不到时用节点框兜底，避免整条线丢失。
func collectLinkCoords(node map[string]interface{}) []anchor {
	var coords []anchor

	if a, ok := anchorCenters[getString(node, "sId")]; ok {
		coords = append(coords, a)
	}

	points, _ := node["points"].([]interface{})
	for _, p := range points {
		pm, _ := p.(map[string]interface{})
		if a, ok := pointAnchor(pm); ok {
			if len(coords) > 0 && math.Abs(coords[len(coords)-1].x-a.x) < 0.1 && math.Abs(coords[len(coords)-1].y-a.y) < 0.1 {
				continue
			}
			coords = append(coords, a)
		}
	}

	if a, ok := anchorCenters[getString(node, "eId")]; ok {
		if len(coords) > 0 && math.Abs(coords[len(coords)-1].x-a.x) < 0.1 && math.Abs(coords[len(coords)-1].y-a.y) < 0.1 {
			// 重合
		} else {
			coords = append(coords, a)
		}
	}

	if len(coords) < 2 {
		x := getFloat(node, "x")
		y := getFloat(node, "y")
		w := getFloat(node, "width")
		h := getFloat(node, "height")
		coords = []anchor{{x: x, y: y, ok: true}, {x: x + w, y: y + h, ok: true}}
	}

	return coords
}

// emitLinkSegments 逐段生成连线图元：
// flowType == none（或缺失）沿用静态贴图；写了非 none 的值改用可流动的 Line 图元。
func emitLinkSegments(node map[string]interface{}, coords []anchor, pc map[string]interface{}, sortArr *[]string) {
	strokeColor := strings.ReplaceAll(getString(node, "strokeColor"), " ", "")
	lineWidth := nodeLineWidth(node)
	flow := isFlowLine(node)
	flowWidth := flowLineWidth(node)

	for i := 0; i < len(coords)-1; i++ {
		x1, y1 := transformPoint(coords[i].x, coords[i].y)
		x2, y2 := transformPoint(coords[i+1].x, coords[i+1].y)
		if flow {
			emitFlowLine(node, x1, y1, x2, y2, flowWidth, strokeColor, pc, sortArr)
			continue
		}
		drawLineSegments(x1, y1, x2, y2, lineWidth, strokeColor, pc, sortArr)
	}
}

// pointAnchor 折点：优先按 id 查锚点中心，兼容直接写 x/y 的写法
func pointAnchor(pm map[string]interface{}) (anchor, bool) {
	if a, ok := anchorCenters[getString(pm, "id")]; ok {
		return a, true
	}
	if _, hasX := pm["x"]; hasX {
		return anchor{x: getFloat(pm, "x"), y: getFloat(pm, "y"), ok: true}, true
	}
	return anchor{}, false
}

// emitFlowLine 生成一段可流动的 Line 图元（替代静态线贴图）：
// left/top 取线段包围盒左上角，width/height 取包围盒尺寸，
// 轨道起点/终点写成相对包围盒的坐标；其余字段默认值与 2D 编辑器的 Line 模块一致。
func emitFlowLine(node map[string]interface{}, x1, y1, x2, y2 float64, lineWidth int, strokeColor string, pc map[string]interface{}, sortArr *[]string) {
	if math.Abs(x2-x1) < 0.5 && math.Abs(y2-y1) < 0.5 {
		return
	}

	left := math.Min(x1, x2)
	top := math.Min(y1, y2)
	width := math.Abs(x2 - x1)
	height := math.Abs(y2 - y1)

	// flowReverse 存在且为 true 时 isReverse 取 "false"，其余情况取 "true"
	isReverse := "true"
	if isFlowReverse(node) {
		isReverse = "false"
	}

	id := nextID()
	pc[id] = map[string]interface{}{
		"borderColor": "#ffffff",
		"borderWidth": "1",
		"bottom":      nil,
		"cornerType":  "angle",
		"duration":    "3",
		"gap":         "1",
		"height":      int(math.Round(height)),
		"hideTrack":   "false",
		"id":          id,
		"isFlow":      "true",
		"isModules":   true,
		"isReverse":   isReverse,
		"isStart":     "false",
		"left":        int(math.Round(left)),
		"lineColor":   pickLineColor(strokeColor),
		"lineStyle":   "solid",
		"lineType":    "dashed",
		"lineWidth":   strconv.Itoa(lineWidth),
		"parentId":    0,
		"right":       nil,
		"showDot":     "hide",
		"top":         int(math.Round(top)),
		"value":       "Line",
		"width":       int(math.Round(width)),
		"track": map[string]interface{}{
			"startPosition": map[string]interface{}{
				"x": int(math.Round(x1 - left)),
				"y": int(math.Round(y1 - top)),
			},
			"endPosition": map[string]interface{}{
				"x": int(math.Round(x2 - left)),
				"y": int(math.Round(y2 - top)),
			},
			"circleList": []interface{}{},
		},
	}
	*sortArr = append(*sortArr, id)
}

// pickLineColor 复用 color_to_img_base.json：源颜色先归一成 RGB 键查出颜色名，
// 未配置的颜色和取图逻辑一样兜底深蓝，再把颜色名转成 Line 图元的 lineColor。
func pickLineColor(strokeColor string) string {
	name, ok := colorToImgBase[toRgbKey(strokeColor)]
	if !ok {
		name = "深蓝"
	}
	if hex, ok := colorNameToHex[name]; ok {
		return hex
	}
	return colorNameToHex["深蓝"]
}

func drawLineSegments(x1, y1, x2, y2 float64, lineWidth int, strokeColor string, pc map[string]interface{}, sortArr *[]string) {
	dx := math.Abs(x2 - x1)
	dy := math.Abs(y2 - y1)

	if dx < 0.5 && dy < 0.5 {
		return
	}

	if dy <= 2 {
		yAvg := (y1 + y2) / 2
		emitHLine(x1, x2, yAvg, lineWidth, strokeColor, pc, sortArr)
		return
	}
	if dx <= 2 {
		xAvg := (x1 + x2) / 2
		emitVLine(y1, y2, xAvg, lineWidth, strokeColor, pc, sortArr)
		return
	}

	// 斜线按真实角度旋转贴图，不再拆成先横后竖的 L 形
	emitRotatedLine(x1, y1, x2, y2, lineWidth, strokeColor, pc, sortArr)
}

// emitRotatedLine 任意角度的连线：水平线贴图按角度旋转，长度取两点距离，中心对齐线段中点
func emitRotatedLine(x1, y1, x2, y2 float64, lineWidth int, strokeColor string, pc map[string]interface{}, sortArr *[]string) {
	length := math.Hypot(x2-x1, y2-y1)
	if length < 1 {
		return
	}
	w := int(math.Round(length))
	angle := int(math.Round(math.Atan2(y2-y1, x2-x1) * 180 / math.Pi))
	cx := (x1 + x2) / 2
	cy := (y1 + y2) / 2
	imgName := pickLineImage(strokeColor, true)
	id := nextID()
	pc[id] = map[string]interface{}{
		"id":        id,
		"value":     "Image",
		"bgColor":   "rgba(0,0,0,0)",
		"bgLayout":  "cover",
		"image":     map[string]interface{}{"url": ImagePrefix + "/" + imgName},
		"left":      int(math.Round(cx)) - w/2,
		"top":       int(math.Round(cy)) - lineWidth/2,
		"width":     w,
		"height":    lineWidth,
		"rotate":    angle,
		"right":     0,
		"bottom":    0,
		"parentId":  0,
		"isModules": true,
	}
	*sortArr = append(*sortArr, id)
}

func emitHLine(x1, x2, y float64, lineWidth int, strokeColor string, pc map[string]interface{}, sortArr *[]string) {
	width := int(math.Round(math.Abs(x2 - x1)))
	if width < 1 {
		width = 1
	}
	left := int(math.Round(math.Min(x1, x2)))
	top := int(math.Round(y)) - lineWidth/2
	// 横向线按中心线上下各让开半个线宽，中心线贴近 y=0 时 top 会是 -lineWidth/2。
	// 全局平移管不了这半格（它来自线宽而不是源坐标），钳到 0，粗细不变，
	// 只影响紧贴画布上边缘的那几根线。
	if top < 0 {
		top = 0
	}
	if left < 0 {
		left = 0
	}
	emitLineImage(left, top, width, lineWidth, strokeColor, true, pc, sortArr)
}

func emitVLine(y1, y2, x float64, lineWidth int, strokeColor string, pc map[string]interface{}, sortArr *[]string) {
	height := int(math.Round(math.Abs(y2 - y1)))
	if height < 1 {
		height = 1
	}
	left := int(math.Round(x)) - lineWidth/2
	top := int(math.Round(math.Min(y1, y2)))
	// 同 emitHLine：紧贴画布左边缘的竖线会因为半个线宽而出负 left，钳到 0。
	if left < 0 {
		left = 0
	}
	if top < 0 {
		top = 0
	}
	emitLineImage(left, top, lineWidth, height, strokeColor, false, pc, sortArr)
}

func emitLineImage(left, top, width, height int, strokeColor string, isHor bool, pc map[string]interface{}, sortArr *[]string) {
	imgName := pickLineImage(strokeColor, isHor)
	id := nextID()
	pc[id] = map[string]interface{}{
		"id":        id,
		"value":     "Image",
		"bgColor":   "rgba(0,0,0,0)",
		"bgLayout":  "cover",
		"image":     map[string]interface{}{"url": ImagePrefix + "/" + imgName},
		"left":      left,
		"top":       top,
		"width":     width,
		"height":    height,
		"rotate":    0,
		"right":     0,
		"bottom":    0,
		"parentId":  0,
		"isModules": true,
	}
	*sortArr = append(*sortArr, id)
}

func pickLineImage(strokeColor string, isHor bool) string {
	base, ok := colorToImgBase[toRgbKey(strokeColor)]
	if !ok {
		base = "深蓝"
	}
	if isHor {
		return base + "_hor.png"
	}
	return base + "_vert.png"
}

func buildPointData(deviceIdentifier string, deviceParam map[string]interface{}) map[string]interface{} {
	pointData := map[string]interface{}{
		"binding":    fmt.Sprintf("bacnet/BacnetIPNetwork/Device_54401/%s_%s", deviceIdentifier, getString(deviceParam, "deviceParam")),
		"deviceName": deviceIdentifier,
		"disabled":   false,
		"name":       getString(deviceParam, "deviceParam"),
		"nameCn":     getString(deviceParam, "deviceParamCn"),
		"nameEn":     getString(deviceParam, "deviceParam"),
		"permission": "ro",
		"pointName":  getString(deviceParam, "deviceParam"),
		"pointType":  1,
		"unit":       getString(deviceParam, "unit"),
	}
	pointData["valueType"] = mapDataType(getString(deviceParam, "dataType"))

	if enumVals, ok := deviceParam["enumValues"].([]interface{}); ok && len(enumVals) > 0 {
		values := make([]map[string]interface{}, 0, len(enumVals))
		for _, ev := range enumVals {
			evm, _ := ev.(map[string]interface{})
			val := getString(evm, "k")
			desc := getString(evm, "v")
			values = append(values, map[string]interface{}{
				"desc":  map[string]interface{}{"cn": desc, "en": enMap[desc]},
				"seqId": parseVal(val),
				"val":   parseVal(val),
			})
		}
		pointData["values"] = values
		pointData["valueType"] = "enum"
	}
	return pointData
}

func buildTextPointData(node map[string]interface{}, deviceParams []interface{}) map[string]interface{} {
	deviceIdentifier := getString(node, "deviceIdentifier")
	deviceParam, _ := deviceParams[0].(map[string]interface{})
	unit := getString(node, "unit")
	name := strings.TrimSpace(getString(node, "name"))
	if name != "" && (strings.Contains(name, ":") || strings.Contains(name, "：")) {
		name = trimSpaceTrailingColon(name)
	}

	pointData := map[string]interface{}{
		"binding":    fmt.Sprintf("bacnet/BacnetIPNetwork/Device_54401/%s_%s", deviceIdentifier, getString(deviceParam, "deviceParam")),
		"deviceName": deviceIdentifier,
		"disabled":   false,
		"name":       name,
		"nameCn":     name,
		"nameEn":     getString(deviceParam, "deviceParam"),
		"permission": "ro",
		"pointName":  getString(deviceParam, "deviceParam"),
		"pointType":  1,
		"unit":       unit,
	}
	pointData["valueType"] = mapDataType(getString(deviceParam, "dataType"))

	if enumVals, ok := deviceParam["enumValues"].([]interface{}); ok && len(enumVals) > 0 {
		values := make([]map[string]interface{}, 0, len(enumVals))
		for _, ev := range enumVals {
			evm, _ := ev.(map[string]interface{})
			val := getString(evm, "k")
			desc := getString(evm, "v")
			values = append(values, map[string]interface{}{
				"desc":  map[string]interface{}{"cn": desc, "en": enMap[desc]},
				"seqId": parseVal(val),
				"val":   parseVal(val),
			})
		}
		pointData["values"] = values
		pointData["valueType"] = "enum"
	}

	return pointData
}

// trimSpaceTrailingColon 去掉首尾空白与末尾的半角/全角冒号，如 "出水温度: " -> "出水温度"
func trimSpaceTrailingColon(s string) string {
	s = strings.TrimSpace(s)
	s = strings.TrimRight(s, ":：")
	return strings.TrimSpace(s)
}

// buildSeries 生成状态图列表：取图完全由「md5 + 状态名」决定，不再查 device_image_map。
// valueType 为 onOff / fault；srcImg 是节点原图及其状态图层副本；
// hasOnOff 表示同一节点下面还会生成 onOff 层，决定故障层常态用透明图还是本体图。
func buildSeries(values []map[string]interface{}, valueType string, srcImg *sceneImage, hasOnOff bool) []map[string]interface{} {
	series := make([]map[string]interface{}, 0, len(values))
	sort.Slice(values, func(i, j int) bool {
		return seqIDNum(values[i]["seqId"]) < seqIDNum(values[j]["seqId"])
	})

	for _, value := range values {
		seqId := value["seqId"]
		val := value["val"]
		descMap := value["desc"].(map[string]interface{})
		name := descMap["cn"]
		stateName, _ := name.(string)

		imgURL := srcImg.stateImageURL(valueType, stateName, hasOnOff)
		if imgURL == "" {
			// imagePool 里没这张图，或原图不含三层约定，无副本可用
			imgURL = ImagePrefix + "/" + defaultImgName
		}

		series = append(series, map[string]interface{}{
			"color": "#13BFA2",
			"id":    seqId,
			"img":   map[string]interface{}{"url": imgURL},
			"name":  name,
			"value": val,
		})
	}

	return series
}

func buildTextSeries(values []map[string]interface{}) []map[string]interface{} {
	series := make([]map[string]interface{}, 0, len(values))
	for _, value := range values {
		seqId := value["seqId"]
		val := value["val"]
		descMap := value["desc"].(map[string]interface{})
		series = append(series, map[string]interface{}{
			"color": "#13BFA2",
			"id":    seqId,
			"img":   map[string]interface{}{},
			"name":  descMap["cn"],
			"value": val,
		})
	}
	return series
}

// seqIDNum 将 seqId（int/float64/string）归一化为 float64，以便排序比较
func seqIDNum(v interface{}) float64 {
	switch n := v.(type) {
	case int:
		return float64(n)
	case float64:
		return n
	case string:
		f, _ := strconv.ParseFloat(n, 64)
		return f
	}
	return 0
}

// hexToRgb 把 "#862320" / "862320" / "#abc" / "#862320ff" 转成 "134,35,32"；无法识别返回 ""。
func hexToRgb(s string) string {
	hex := strings.ToLower(strings.TrimSpace(strings.TrimPrefix(s, "#")))
	switch len(hex) {
	case 3: // #abc -> aabbcc
		r := []rune(hex)
		hex = string([]rune{r[0], r[0], r[1], r[1], r[2], r[2]})
	case 8: // #rrggbbaa 丢弃 alpha
		hex = hex[:6]
	case 6:
	default:
		return ""
	}
	nums := make([]string, 0, 3)
	for i := 0; i < 6; i += 2 {
		n, err := strconv.ParseInt(hex[i:i+2], 16, 32)
		if err != nil {
			return ""
		}
		nums = append(nums, strconv.FormatInt(n, 10))
	}
	return strings.Join(nums, ",")
}

// toRgbKey 把任意颜色写法归一成源 JSON 使用的 "R,G,B"：
// 支持 "#862320"、"862320"、"rgb(134, 35, 32)"、"rgba(134, 35, 32, 1)"、"134, 35, 32"。
func toRgbKey(color string) string {
	s := strings.ToLower(strings.TrimSpace(color))
	if strings.HasPrefix(s, "#") {
		return hexToRgb(s)
	}
	if !strings.Contains(s, ",") {
		return hexToRgb(s) // 不带 # 的纯 hex，如 "862320"
	}
	if i := strings.IndexByte(s, '('); i >= 0 {
		s = s[i+1:]
		if j := strings.IndexByte(s, ')'); j >= 0 {
			s = s[:j]
		}
	}
	parts := strings.Split(s, ",")
	if len(parts) < 3 {
		return ""
	}
	nums := make([]string, 0, 3)
	for _, p := range parts[:3] {
		n, err := strconv.Atoi(strings.TrimSpace(p))
		if err != nil {
			return ""
		}
		if n < 0 {
			n = 0
		}
		if n > 255 {
			n = 255
		}
		nums = append(nums, strconv.Itoa(n))
	}
	return strings.Join(nums, ",")
}

// 旧配置里已经写成 "134,35,32" 的也能原样通过，不会失效。
func expandColorKeys(m map[string]string) map[string]string {
	res := make(map[string]string, len(m))
	for k, v := range m {
		if key := toRgbKey(k); key != "" {
			res[key] = v
		} else {
			fmt.Printf("忽略无法识别的颜色配置: %q -> %s\n", k, v)
		}
	}
	return res
}

func nextID() string {
	idCounter++
	return strconv.FormatInt(idCounter, 10)
}

func getString(m map[string]interface{}, key string) string {
	if m == nil {
		return ""
	}
	v, ok := m[key]
	if !ok {
		return ""
	}
	s, _ := v.(string)
	return s
}

func getFloat(m map[string]interface{}, key string) float64 {
	if m == nil {
		return 0
	}
	v, ok := m[key]
	if !ok {
		return 0
	}
	switch val := v.(type) {
	case float64:
		return val
	case int:
		return float64(val)
	case string:
		f, _ := strconv.ParseFloat(val, 64)
		return f
	}
	return 0
}

func mapDataType(dataType string) string {
	switch dataType {
	case "String":
		return "string"
	case "Int":
		return "int"
	case "Float":
		return "float"
	case "Boolean":
		return "boolean"
	default:
		return "string"
	}
}

func parseVal(val string) interface{} {
	if i, err := strconv.Atoi(val); err == nil {
		return i
	}
	if f, err := strconv.ParseFloat(val, 64); err == nil {
		return f
	}
	return val
}
