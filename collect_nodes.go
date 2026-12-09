// ============================================================================
//
//	collect_nodes.go —— 参数看板组件生成（modeRegistry 的 collect 模式）
//
//	把带标题（LableNode）与测点（TextNode）的场景 JSON 解析为参数看板组件：
//	- label 配对模式：行标签 + 测点双列重复区域（如主机参数）
//	- title 标题区域模式：区域标题 + 下方测点（如高级参数）
//
//	输入 / 输出 / 配置的落点遵循 paths.go 的统一约定：
//	- 输入：场景 JSON（Web 模式落盘为一次性临时目录里的 input.json，
//	  命令行模式为 exe 同目录的 input.json）
//	- 输出：out/output.json
//	- 配置：exe 同目录 config/params_board.json，可在页面的「转换配置」里
//	  在线编辑；每次转换开头由 loadConfigs 重新读盘，保存即生效
//
// ============================================================================
package main

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// ---------------- 保持插入顺序的 JSON 对象（对应 JS 对象字面量） ----------------

// undefinedType 对应 JS 的 undefined：字段不输出（与 JSON.stringify 行为一致）
type undefinedType struct{}

var undefined = undefinedType{}

// Obj 是有序 JSON 对象。Set 覆盖已有 key 时只改值、不改位置，等价于 JS 的 obj.k = v
type Obj struct {
	keys []string
	vals map[string]interface{}
}

func NewObj() *Obj {
	return &Obj{vals: make(map[string]interface{})}
}

func (o *Obj) Set(k string, v interface{}) {
	if _, isUndef := v.(undefinedType); isUndef {
		return
	}
	if _, exists := o.vals[k]; !exists {
		o.keys = append(o.keys, k)
	}
	o.vals[k] = v
}

func (o *Obj) Get(k string) interface{} {
	v, ok := o.vals[k]
	if !ok {
		return undefined
	}
	return v
}

func (o *Obj) Keys() []string { return o.keys }

// Clone 复制对象并剔除指定 key，保持其余 key 的原有顺序
// （对应 JS 的 const { a, b, ...rest } = obj 解构）
func (o *Obj) Clone(exclude ...string) *Obj {
	skip := make(map[string]bool, len(exclude))
	for _, e := range exclude {
		skip[e] = true
	}
	dst := NewObj()
	for _, k := range o.keys {
		if !skip[k] {
			dst.Set(k, o.vals[k])
		}
	}
	return dst
}

// ---------------- 取值与类型辅助 ----------------

type Node = map[string]interface{}

// getField 取不到时返回 undefined 哨兵（区别于显式的 null）
func getField(n Node, k string) interface{} {
	v, ok := n[k]
	if !ok {
		return undefined
	}
	return v
}

func numOf(v interface{}) (float64, bool) {
	switch t := v.(type) {
	case float64:
		return t, true
	case int:
		return float64(t), true
	case int64:
		return float64(t), true
	}
	return 0, false
}

// isNumField 对应 JS 的 typeof n[k] === 'number'
func isNumField(n Node, k string) bool {
	_, ok := numOf(getField(n, k))
	return ok
}

// truthy 对应 JS 的真假判断（undefined / null / false / 0 / NaN / "" 为假）
func truthy(v interface{}) bool {
	switch t := v.(type) {
	case nil:
		return false
	case undefinedType:
		return false
	case bool:
		return t
	case float64:
		return t != 0 && !math.IsNaN(t)
	case string:
		return t != ""
	}
	return true
}

// toStr 对应 JS 的 String(v) 与字符串拼接语义
func toStr(v interface{}) string {
	switch t := v.(type) {
	case nil:
		return "null"
	case undefinedType:
		return "undefined"
	case string:
		return t
	case bool:
		if t {
			return "true"
		}
		return "false"
	case float64:
		return formatNum(t)
	}
	return fmt.Sprintf("%v", v)
}

// formatNum 用 JS Number 转字符串的风格输出数值
func formatNum(f float64) string {
	if math.IsNaN(f) {
		return "NaN"
	}
	if math.IsInf(f, 1) {
		return "Infinity"
	}
	if math.IsInf(f, -1) {
		return "-Infinity"
	}
	if f == math.Trunc(f) && math.Abs(f) < 1e21 {
		return strconv.FormatInt(int64(f), 10)
	}
	return strconv.FormatFloat(f, 'g', -1, 64)
}

var trailingColon = regexp.MustCompile(`[:：][ \t\r\n\f\v]*$`)

// trimTrailingColon 去掉文本末尾的冒号（半角/全角）
func trimTrailingColon(s string) string {
	return trailingColon.ReplaceAllString(s, "")
}

// ---------------- JSON 输出（对齐 JSON.stringify(v, null, 2)） ----------------

func writeString(b *strings.Builder, s string) {
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"':
			b.WriteString("\\\"")
		case '\\':
			b.WriteString("\\\\")
		case '\n':
			b.WriteString("\\n")
		case '\r':
			b.WriteString("\\r")
		case '\t':
			b.WriteString("\\t")
		case '\b':
			b.WriteString("\\b")
		case '\f':
			b.WriteString("\\f")
		default:
			if r < 0x20 || r == 0x2028 || r == 0x2029 {
				fmt.Fprintf(b, "\\u%04x", r)
			} else {
				b.WriteRune(r)
			}
		}
	}
	b.WriteByte('"')
}

func writeValue(b *strings.Builder, v interface{}, depth int) {
	ind := strings.Repeat("  ", depth)
	indInner := strings.Repeat("  ", depth+1)
	switch t := v.(type) {
	case *Obj:
		if len(t.keys) == 0 {
			b.WriteString("{}")
			return
		}
		b.WriteString("{\n")
		for i, k := range t.keys {
			if i > 0 {
				b.WriteString(",\n")
			}
			b.WriteString(indInner)
			writeString(b, k)
			b.WriteString(": ")
			writeValue(b, t.vals[k], depth+1)
		}
		b.WriteString("\n" + ind + "}")
	case []interface{}:
		if len(t) == 0 {
			b.WriteString("[]")
			return
		}
		b.WriteString("[\n")
		for i, e := range t {
			if i > 0 {
				b.WriteString(",\n")
			}
			b.WriteString(indInner)
			writeValue(b, e, depth+1)
		}
		b.WriteString("\n" + ind + "]")
	case string:
		writeString(b, t)
	case bool:
		if t {
			b.WriteString("true")
		} else {
			b.WriteString("false")
		}
	case int:
		b.WriteString(strconv.Itoa(t))
	case float64:
		if math.IsNaN(t) || math.IsInf(t, 0) {
			b.WriteString("null") // JSON.stringify 对 NaN/Infinity 输出 null
			return
		}
		b.WriteString(formatNum(t))
	case nil:
		b.WriteString("null")
	case undefinedType:
		b.WriteString("null") // 理论上不会到达：Obj.Set 已过滤 undefined
	case map[string]interface{}:
		// 兜底：普通 map 按键名排序输出（正常流程中对象一律用 *Obj 承载）
		keys := make([]string, 0, len(t))
		for k := range t {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		obj := NewObj()
		for _, k := range keys {
			obj.Set(k, t[k])
		}
		writeValue(b, obj, depth)
	default:
		// 兜底：其余类型（如切片的具体类型）交给 encoding/json
		bs, err := json.Marshal(t)
		if err != nil {
			b.WriteString("null")
			return
		}
		b.Write(bs)
	}
}

// ---------------- 配置文件 ----------------

// boardConfigFile collect 模式的看板解析配置文件名（exe 同目录 config/ 下）。
const boardConfigFile = "params_board.json"

// defaultBoardConfig 内置默认值：磁盘上缺该配置文件时自动生成，也用于页面的「填入内置默认」。
var defaultBoardConfig = Config{
	Table:   []interface{}{"1#冷水主机", "2#冷水主机", "3#冷水主机", "4#冷水主机"},
	Column:  []interface{}{2, 2, 2, 2},
	RowNum:  [][]float64{{17, 14}, {17, 14}, {17, 14}, {17, 14}},
	XOffset: 20,
	Mode:    "label",
}

// boardConfig 看板解析配置。运行期由 loadConfigs() 在每次转换开头重新读盘填充，
// 因此在页面「转换配置」中保存 params_board.json 后无需重启即生效。
var boardConfig Config

type Config struct {
	Table   []interface{} `json:"table"`
	Column  []interface{} `json:"column"`
	RowNum  [][]float64   `json:"rowPointNum"`
	XOffset float64       `json:"XOffset"`
	Mode    string        `json:"mode"` // "label" / "title"，空串表示未配置
}

func (c *Config) columnAt(i int) (float64, bool) {
	if i < 0 || i >= len(c.Column) {
		return 0, false
	}
	return numOf(c.Column[i])
}

func (c *Config) tableAt(i int) interface{} {
	if i < 0 || i >= len(c.Table) {
		return undefined
	}
	return c.Table[i]
}

// rowPointNumAt 取 rowPointNum[t][c]，越界返回 NaN（不参与比较）
func (c *Config) rowPointNumAt(t, col int) (float64, bool) {
	if t < 0 || t >= len(c.RowNum) || col < 0 || col >= len(c.RowNum[t]) {
		return 0, false
	}
	return c.RowNum[t][col], true
}

// ---------------- 字段构造 ----------------

// convertEnumValues 把 deviceParams[0].enumValues（[{k, v}]）转换成模板 values 格式：
// [{ desc: { cn, en }, seqId, val }]；无枚举时返回 nil（对应 JS 的 undefined）
func convertEnumValues(enumValues interface{}) []interface{} {
	list, ok := enumValues.([]interface{})
	if !ok || len(list) == 0 {
		return nil
	}
	out := make([]interface{}, 0, len(list))
	for i, e := range list {
		em, ok := e.(Node)
		if !ok {
			em = Node{}
		}
		desc := NewObj()
		desc.Set("cn", getField(em, "v"))
		en := getField(em, "en")
		if truthy(en) {
			desc.Set("en", en)
		} else {
			desc.Set("en", "") // 数据源暂无英文，留空
		}
		item := NewObj()
		item.Set("desc", desc)
		item.Set("seqId", i)
		item.Set("val", i) // 对应 JS 的 Number(i)，从 0 开始
		out = append(out, item)
	}
	return out
}

// buildPointItem 提取 TextNode（测点）的绑定信息
// nonEnumValueType：无枚举时 valueType 的取值（label 模式为 string，title 模式为 number）
func buildPointItem(n Node, nonEnumValueType string) *Obj {
	item := NewObj()
	item.Set("elementType", getField(n, "elementType"))
	item.Set("x", getField(n, "x"))
	item.Set("y", getField(n, "y"))
	item.Set("text", getField(n, "text"))
	item.Set("unit", getField(n, "unit"))

	dps, ok := getField(n, "deviceParams").([]interface{})
	if !ok || len(dps) == 0 {
		return item
	}
	dp, ok := dps[0].(Node)
	if !ok {
		return item
	}
	values := convertEnumValues(getField(dp, "enumValues"))
	if values != nil {
		item.Set("values", values)
	}
	item.Set("deviceName", getField(n, "deviceIdentifier"))
	item.Set("binding", "bacnet/BacnetIPNetwork/"+toStr(getField(n, "deviceIdentifier"))+"/"+toStr(getField(dp, "identifier")))
	item.Set("nameCn", getField(dp, "deviceParamCn"))
	item.Set("nameEn", getField(dp, "deviceParamEn"))
	item.Set("pointName", getField(dp, "deviceParam"))
	item.Set("pointType", 1)
	item.Set("permission", "rw")
	if values != nil {
		item.Set("type", "select")
	} else {
		item.Set("type", "number")
	}
	item.Set("unit", getField(n, "unit")) // unit 取父级节点的 unit
	if values != nil {
		item.Set("valueType", "enum")
	} else {
		item.Set("valueType", nonEnumValueType)
	}
	item.Set("height", "20")
	item.Set("width", "90")
	item.Set("name", getField(n, "name"))
	return item
}

// ---------------- 分组结构 ----------------

// lgroup 对应 JS 里的分组对象 { x, count, labels, points }
// labels 只保留标签文本（顺序与 y 正排序一致）
type lgroup struct {
	x      float64
	count  int
	labels []interface{}
	points []*Obj
}

// Widget 是流水线的中间产物：组件标题 + 测点列表
type Widget struct {
	Content interface{}
	Points  []*Obj
}

// ---------------- label 模式：x 聚类 → 配对合并 → 比较拆分 → 插排 ----------------

func runLabelMode(cfg *Config, tol float64, labelNodes, validPoints []Node) []Widget {
	type cluster struct {
		reprX float64
		items []Node
	}
	clusters := make([]*cluster, 0)

	// 按 x 聚类：|node.x - 组代表x| <= tol 即归入该组（组的代表 x 取组内平均值）
	for _, node := range append(append([]Node{}, labelNodes...), validPoints...) {
		nx, _ := numOf(getField(node, "x"))
		var matched *cluster
		for _, c := range clusters {
			if math.Abs(nx-c.reprX) <= tol {
				matched = c
				break
			}
		}
		if matched != nil {
			matched.items = append(matched.items, node)
			sum := 0.0
			for _, n := range matched.items {
				v, _ := numOf(getField(n, "x"))
				sum += v
			}
			matched.reprX = sum / float64(len(matched.items))
		} else {
			clusters = append(clusters, &cluster{reprX: nx, items: []Node{node}})
		}
	}

	// 组之间按 x 排序；组内区分 labels / points，各按 y 正排序；count 为 1 的组不输出
	filtered := make([]*cluster, 0, len(clusters))
	for _, c := range clusters {
		if len(c.items) > 1 {
			filtered = append(filtered, c)
		}
	}
	sort.SliceStable(filtered, func(i, j int) bool { return filtered[i].reprX < filtered[j].reprX })

	byTypeY := func(items []Node, t string) []Node {
		out := make([]Node, 0, len(items))
		for _, n := range items {
			if toStr(getField(n, "elementType")) == t {
				out = append(out, n)
			}
		}
		sort.SliceStable(out, func(i, j int) bool {
			ay, _ := numOf(getField(out[i], "y"))
			by, _ := numOf(getField(out[j], "y"))
			return ay < by
		})
		return out
	}

	result := make([]*lgroup, 0, len(filtered))
	for _, c := range filtered {
		g := &lgroup{x: c.reprX, count: len(c.items)}
		for _, n := range byTypeY(c.items, "LableNode") {
			g.labels = append(g.labels, getField(n, "text"))
		}
		for _, n := range byTypeY(c.items, "TextNode") {
			g.points = append(g.points, buildPointItem(n, "string"))
		}
		result = append(result, g)
	}

	// 合并：第 1 组的 labels + 第 2 组的 points，第 3 组 labels + 第 4 组 points，依此类推
	// 合并即把 labels 按顺序的 text 赋给对应 points 的 name
	hasLabels := false
	for _, g := range result {
		if len(g.labels) > 0 {
			hasLabels = true
			break
		}
	}
	merged := make([]*lgroup, 0, len(result))
	if hasLabels {
		for i := 0; i < len(result); i += 2 {
			if i+1 >= len(result) {
				continue
			}
			labelGroup, pointGroup := result[i], result[i+1]
			points := make([]*Obj, 0, len(pointGroup.points))
			for j, p := range pointGroup.points {
				var name interface{} = ""
				if j < len(labelGroup.labels) {
					if s, ok := labelGroup.labels[j].(string); ok {
						name = trimTrailingColon(s) // 去掉末尾冒号
					}
				}
				// name 置于首位，其余字段沿用原顺序（等价于 { name, ...rest }）
				np := NewObj()
				np.Set("name", name)
				rest := p.Clone("name")
				for _, k := range rest.Keys() {
					np.Set(k, rest.Get(k))
				}
				points = append(points, np)
			}
			merged = append(merged, &lgroup{x: pointGroup.x, count: len(points), points: points})
		}
	} else {
		// 无 LableNode：跳过配对合并，直接取各分组的 points
		for _, g := range result {
			merged = append(merged, &lgroup{x: g.x, count: len(g.points), points: g.points})
		}
	}

	// 按 table/column 顺序生成期望测点数序列：
	// merged[0]↔rowPointNum[0][0], merged[1]↔rowPointNum[0][1], merged[2]↔rowPointNum[1][0]...
	expectedSeq := make([]float64, 0)
	for t := 0; t < len(cfg.Table); t++ {
		cv, ok := cfg.columnAt(t)
		if !ok {
			continue
		}
		for c := 0; c < int(cv); c++ {
			if v, ok := cfg.rowPointNumAt(t, c); ok {
				expectedSeq = append(expectedSeq, v)
			}
		}
	}

	// 比较 count：points 比期望数量多余的拆成新项放到 merged 末尾；
	// 超出期望序列剩余未匹配的组，整体也追加到 merged 末尾
	keep := make([]*lgroup, 0, len(merged))
	extras := make([]*lgroup, 0)
	for i, g := range merged {
		if i >= len(expectedSeq) {
			extras = append(extras, g)
			continue
		}
		exp := int(expectedSeq[i])
		if len(g.points) > exp {
			extra := make([]*Obj, len(g.points)-exp)
			copy(extra, g.points[exp:])
			g.points = g.points[:exp]
			g.count = exp
			extras = append(extras, &lgroup{x: g.x, count: len(extra), points: extra})
		}
		keep = append(keep, g)
	}
	finalMerged := append(append([]*lgroup{}, keep...), extras...)

	// 插排：第 1 项与第 2 项的 points 交错排列，第 3 项与第 4 项，依此类推
	interleaved := make([]*lgroup, 0, len(finalMerged))
	if hasLabels {
		for i := 0; i < len(finalMerged); i += 2 {
			a := finalMerged[i]
			if i+1 >= len(finalMerged) {
				interleaved = append(interleaved, a)
				continue
			}
			b := finalMerged[i+1]
			points := make([]*Obj, 0, len(a.points)+len(b.points))
			maxLen := len(a.points)
			if len(b.points) > maxLen {
				maxLen = len(b.points)
			}
			for j := 0; j < maxLen; j++ {
				if j < len(a.points) {
					points = append(points, a.points[j])
				}
				if j < len(b.points) {
					points = append(points, b.points[j])
				}
			}
			interleaved = append(interleaved, &lgroup{x: a.x, count: len(points), points: points})
		}
	} else {
		// 无 LableNode：跳过插排，直接使用比较拆分后的分组
		interleaved = append(interleaved, finalMerged...)
	}

	// 组件标题取 table 对应项
	widgets := make([]Widget, 0, len(interleaved))
	for index, g := range interleaved {
		widgets = append(widgets, Widget{Content: cfg.tableAt(index), Points: g.points})
	}
	return widgets
}

// ---------------- title 模式：测点归属上方最近标题，每个区域一个组件 ----------------

type region struct {
	title  string
	x      float64
	y      float64
	points []Node
}

func runTitleMode(cfg *Config, tol float64, labelNodes, validPoints []Node) []Widget {
	// 标题归属：每个测点归到其上方（label.y < point.y）最近一行、且水平距离最近的标题
	// 同一行判定：label.y 在 (topY - tol, topY] 区间内视为同一行
	regions := make([]*region, 0, len(labelNodes))
	for _, l := range labelNodes {
		lx, _ := numOf(getField(l, "x"))
		ly, _ := numOf(getField(l, "y"))
		text := getField(l, "text")
		title := ""
		if truthy(text) {
			title = trimTrailingColon(toStr(text))
		}
		regions = append(regions, &region{title: title, x: lx, y: ly, points: []Node{}})
	}

	for _, p := range validPoints {
		px, _ := numOf(getField(p, "x"))
		py, _ := numOf(getField(p, "y"))
		above := make([]*region, 0, len(regions))
		for _, r := range regions {
			if r.y < py {
				above = append(above, r)
			}
		}
		if len(above) == 0 {
			// 走 stdout：Web 模式的转换日志只捕获 stdout，stderr 不会出现在页面上
			fmt.Printf("警告：测点 (%s, %s) 上方没有标题，未归属任何区域\n", formatNum(px), formatNum(py))
			continue
		}
		topY := above[0].y
		for _, r := range above[1:] {
			if r.y > topY {
				topY = r.y
			}
		}
		sameRow := make([]*region, 0, len(above))
		for _, r := range above {
			if r.y > topY-tol {
				sameRow = append(sameRow, r)
			}
		}
		owner := sameRow[0]
		for _, r := range sameRow[1:] {
			if math.Abs(px-r.x) < math.Abs(px-owner.x) {
				owner = r
			}
		}
		owner.points = append(owner.points, p)
	}

	// 区域与 table 配置对位：按标题文本匹配 table，匹配不到按 y、x 顺序兜底
	sortedRegions := append([]*region{}, regions...)
	sort.SliceStable(sortedRegions, func(i, j int) bool {
		if sortedRegions[i].y != sortedRegions[j].y {
			return sortedRegions[i].y < sortedRegions[j].y
		}
		return sortedRegions[i].x < sortedRegions[j].x
	})
	orderedRegions := make([]*region, 0, len(cfg.Table))
	for i := range cfg.Table {
		name := toStr(cfg.tableAt(i))
		var matched *region
		for _, r := range sortedRegions {
			if r.title == name {
				matched = r
				break
			}
		}
		if matched != nil {
			orderedRegions = append(orderedRegions, matched)
			continue
		}
		orderedRegions = append(orderedRegions, &region{title: name, x: 0, y: 0, points: []Node{}})
	}

	// 组内测点按 y 正排序，并与 rowPointNum 校验
	for i, r := range orderedRegions {
		sort.SliceStable(r.points, func(a, b int) bool {
			ay, _ := numOf(getField(r.points[a], "y"))
			by, _ := numOf(getField(r.points[b], "y"))
			return ay < by
		})
		expect := "undefined"
		if v, ok := cfg.rowPointNumAt(i, 0); ok {
			expect = formatNum(v)
		}
		flag := "✗ 期望 " + expect
		if expect == formatNum(float64(len(r.points))) {
			flag = "✓"
		}
		fmt.Printf("区域 %q (y=%s): 实际 %d 点 %s\n", r.title, formatNum(r.y), len(r.points), flag)
	}

	widgets := make([]Widget, 0, len(orderedRegions))
	for _, r := range orderedRegions {
		points := make([]*Obj, 0, len(r.points))
		for _, n := range r.points {
			// 剔除中间过程字段；name 写在最后，回退逻辑才能生效
			item := buildPointItem(n, "number")
			rest := item.Clone("elementType", "x", "y", "text")
			name := rest.Get("name")
			if !truthy(name) {
				name = rest.Get("nameCn")
			}
			if !truthy(name) {
				name = ""
			}
			rest.Set("name", name)
			points = append(points, rest)
		}
		widgets = append(widgets, Widget{Content: r.title, Points: points})
	}
	return widgets
}

// ---------------- 组件默认模板（内联自 主机参数temp.json 的 1794468417115 组件） ----------------

func tplWidget() *Obj {
	o := NewObj()
	o.Set("bgColor", "#e9ebf0")
	o.Set("bgLayout", "contain")
	o.Set("bgPaddingBottom", "0")
	o.Set("bgPaddingLeft", "0")
	o.Set("bgPaddingRight", "0")
	o.Set("bgPaddingTop", "0")
	o.Set("borderColor", "#fff")
	o.Set("borderType", "solid")
	o.Set("borderWidth", 0)
	o.Set("bottom", 625.0)
	o.Set("color", "#1c1a27")
	o.Set("columnGap", 0)
	o.Set("columns", "2")
	o.Set("confirm", true)
	o.Set("content", "1#冷水主机")
	o.Set("dataFontSize", "14")
	o.Set("dataFontWeight", "normal")
	o.Set("fontFamily", "")
	o.Set("fontSize", "14")
	o.Set("fontWeight", "normal")
	o.Set("height", 0.0)
	o.Set("id", "1794468417115")
	o.Set("isModules", true)
	o.Set("labelColor", "")
	o.Set("layout", "horizontal")
	o.Set("lbBorderRadius", 0)
	o.Set("left", 0.0)
	o.Set("letterSpacing", 0)
	o.Set("lineHeight", "2")
	o.Set("ltBorderRadius", 0)
	o.Set("paddingBottom", "3")
	o.Set("paddingLeft", "10")
	o.Set("paddingRight", "10")
	o.Set("paddingTop", "3")
	o.Set("parentId", 0)
	o.Set("pointBorderColor", "#000")
	o.Set("pointBorderType", "solid")
	o.Set("pointBorderWidth", 0)
	o.Set("pointEvenBgColor", "#ffffff")
	o.Set("pointOddBgColor", "#d3dbed")
	o.Set("rbBorderRadius", 0)
	o.Set("right", 1360.0)
	o.Set("rotate", 0)
	o.Set("rowGap", 0)
	o.Set("rtBorderRadius", 0)
	o.Set("shadowBlur", "0")
	o.Set("shadowColor", "#666")
	o.Set("shadowType", "outer")
	o.Set("shadowX", "0")
	o.Set("shadowY", "0")
	o.Set("showTitle", true)
	o.Set("textAlign", "right")
	o.Set("titlePaddingBottom", "5")
	o.Set("titlePaddingLeft", "20")
	o.Set("titlePaddingRight", 20)
	o.Set("titlePaddingTop", "5")
	o.Set("titlebgColor", "#369bff")
	o.Set("titlecolor", "#ffffff")
	o.Set("titlefontFamily", "")
	o.Set("titlefontSize", 16)
	o.Set("titlefontWeight", "bold")
	o.Set("titleletterSpacing", 0)
	o.Set("titlelineHeight", 1.2)
	o.Set("titletextAlign", "center")
	o.Set("top", 25.0)
	o.Set("value", "ControlBoard")
	o.Set("width", 300.0)
	return o
}

// 背景模板数据（内联自 主机参数temp.json）
func tplBg() *Obj {
	image := NewObj()
	image.Set("height", 625.0)
	image.Set("url", "/bascada/2d/image_1440_bg.png")
	image.Set("width", 1240.0)
	o := NewObj()
	o.Set("bgLayout", "contain")
	o.Set("color", "#1c1a27")
	o.Set("fontSize", "14")
	o.Set("height", 625.0)
	o.Set("image", image)
	o.Set("width", 1240.0)
	return o
}

// genUniqueId 生成不重复的时间戳 id
func genUniqueId(used map[string]bool) string {
	id := time.Now().UnixNano() / int64(time.Millisecond)
	s := strconv.FormatInt(id, 10)
	for used[s] {
		id++
		s = strconv.FormatInt(id, 10)
	}
	used[s] = true
	return s
}

// ---------------- 主流程 ----------------

// runCollectNodes 参数看板组件生成（modeRegistry 的 collect 模式入口）。
// 输入输出遵循 paths.go 的统一约定：场景 JSON 为 input.json，结果写入 out/output.json；
// 解析参数取 config 目录下的 params_board.json（页面「转换配置」在线编辑）。
func runCollectNodes() {
	// 每次转换开头重新读盘，配置页面保存后无需重启即生效
	loadConfigs()
	cfg := &boardConfig

	srcPath := resolveInAppDir(sourceFileName)
	ensureFileExists(srcPath, "场景文件")
	data, ok := loadJson(srcPath).(Node)
	if !ok {
		exitf("数据源格式不正确：%s", filepath.Base(srcPath))
	}

	var nodes []Node
	if childs, ok := data["childs"].([]interface{}); ok && len(childs) > 0 {
		if first, ok := childs[0].(Node); ok {
			if inner, ok := first["childs"].([]interface{}); ok {
				for _, n := range inner {
					if m, ok := n.(Node); ok {
						nodes = append(nodes, m)
					}
				}
			}
		}
	}

	// 采集有效节点：忽略 node 类型；过滤没有 deviceParams 的 TextNode
	var labelNodes, validPoints []Node
	for _, n := range nodes {
		et := toStr(getField(n, "elementType"))
		if et == "node" {
			continue
		}
		if !isNumField(n, "x") || !isNumField(n, "y") {
			continue
		}
		switch et {
		case "LableNode":
			labelNodes = append(labelNodes, n)
		case "TextNode":
			dps, ok := getField(n, "deviceParams").([]interface{})
			if !ok || len(dps) == 0 {
				continue
			}
			validPoints = append(validPoints, n)
		}
	}

	// 模式判定：配置文件优先，其次按数据特征自动识别
	// title 模式特征：标题数量与 table 一致，且测点数量多于标题（标题不是行级标签）
	mode := cfg.Mode
	fromConfig := mode == "label" || mode == "title"
	if !fromConfig {
		if len(labelNodes) > 0 && len(labelNodes) == len(cfg.Table) && len(validPoints) > len(labelNodes) {
			mode = "title"
		} else {
			mode = "label"
		}
	}

	var widgets []Widget
	if mode == "title" {
		widgets = runTitleMode(cfg, cfg.XOffset, labelNodes, validPoints)
	} else {
		widgets = runLabelMode(cfg, cfg.XOffset, labelNodes, validPoints)
	}
	suffix := "（自动识别）"
	if fromConfig {
		suffix = "（配置文件指定）"
	}
	fmt.Printf("布局模式：%s%s，共遍历 %d 个节点（标题/标签 %d 个，有效测点 %d 个）\n",
		mode, suffix, len(nodes), len(labelNodes), len(validPoints))

	usedIds := make(map[string]bool)
	sortIDs := make([]interface{}, 0, len(widgets))
	pc := NewObj()

	// 画板尺寸与元素间距（居中布局用）
	const canvasWidth = 1240.0
	const canvasHeight = 625.0
	const gap = 10.0

	// 先算出各组件高度，用于整体居中（列数缺失时高度置 NaN，与 JS 的 undefined 参与算术一致）
	heights := make([]float64, len(widgets))
	for index, g := range widgets {
		colVal, colOK := cfg.columnAt(index)
		heights[index] = math.NaN()
		if colOK {
			heights[index] = float64(len(g.Points))/colVal*35 + 20 // 35 为行高，20 为标题区
		}
	}
	// 水平：总宽 = 所有组件宽度 + 间距，起始 left 使整体在画板中居中
	widgetWidth, _ := numOf(tplWidget().Get("width"))
	totalWidth := float64(len(widgets))*widgetWidth + float64(len(widgets)-1)*gap
	leftCursor := (canvasWidth - totalWidth) / 2
	for index, g := range widgets {
		colVal, colOK := cfg.columnAt(index)
		id := genUniqueId(usedIds)
		sortIDs = append(sortIDs, id)
		tpl := tplWidget()
		height := heights[index]
		// 垂直：各组件按自身高度在画板中上下居中
		top := (canvasHeight - height) / 2
		tpl.Set("id", id)
		tpl.Set("left", leftCursor)                          // 按总宽居中后依次递增（组件宽 + 间距）
		tpl.Set("right", canvasWidth-leftCursor-widgetWidth) // 与 left 关于画板水平对称
		tpl.Set("height", height)
		tpl.Set("top", top)                        // 按自身高度上下居中
		tpl.Set("bottom", canvasHeight-top-height) // 与 top 关于画板垂直对称
		tpl.Set("content", g.Content)              // 组件标题
		if colOK {
			tpl.Set("columns", formatNum(colVal)) // 列数取 column 对应项（模板中为字符串）
		} else {
			tpl.Set("columns", "undefined")
		}
		// 剔除中间过程字段，只保留模板要求的字段
		points := make([]interface{}, 0, len(g.Points))
		for _, p := range g.Points {
			points = append(points, p.Clone("elementType", "x", "y", "text"))
		}
		tpl.Set("pointList", points)
		pc.Set(id, tpl)
		leftCursor += widgetWidth + gap
	}
	pc.Set("bg", tplBg())
	pc.Set("sort", sortIDs)

	option := NewObj()
	option.Set("pc", pc)
	option.Set("2.5d", NewObj())
	output := NewObj()
	output.Set("option", option)
	output.Set("theme", "light")
	output.Set("exportSource", "midea-bascada")

	var b strings.Builder
	writeValue(&b, output, 0)
	outPath := resolveOutputPath(outputFileName)
	if err := os.WriteFile(outPath, []byte(b.String()), 0644); err != nil {
		exitf("写出文件失败：%s", err)
	}

	fmt.Printf("生成组件 %d 个 → %s\n", len(sortIDs), outPath)
	for i, v := range sortIDs {
		id := toStr(v)
		w := pc.Get(id).(*Obj)
		pl, _ := w.Get("pointList").([]interface{})
		fmt.Printf("组件%d: id=%s, content=%q, columns=%s, pointList=%d项\n",
			i+1, id, toStr(w.Get("content")), toStr(w.Get("columns")), len(pl))
	}
}
