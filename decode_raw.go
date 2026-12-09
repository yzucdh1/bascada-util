package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"strings"
)

// decodeRawData 原始数据解码：依次识别并解开 base64（H4sI 开头的 gzip 数据）与
// data URI（;base64），最多嵌套 20 层，返回最终文本。
// trace 为 nil 时不输出过程日志；decode 模式与 device 模式的一步转换共用这套逻辑。
func decodeRawData(raw []byte, trace func(format string, args ...interface{})) []byte {
	if trace == nil {
		trace = func(string, ...interface{}) {}
	}
	data := strings.TrimSpace(string(raw))
	trace("输入大小：%d 字节", len(data))
	trace("前 40 字符：%q", truncate(data, 40))

	depth := 0
	const maxDepth = 20
	for depth < maxDepth {
		depth++
		trace("--- 第 %d 层：前 40 字符 %q ---", depth, truncate(data, 40))

		if strings.HasPrefix(data, "H4sI") || strings.HasPrefix(data, "h4si") {
			decoded, err := decodeBase64Loose(data)
			if err != nil {
				trace("base64 解码失败：%v", err)
				break
			}
			trace("base64 解开 %d 字节，头部：% x", len(decoded), head(decoded, 4))

			if len(decoded) >= 2 && decoded[0] == 0x1f && decoded[1] == 0x8b {
				text, err := gunzipText(decoded)
				if err != nil {
					trace("gunzip 失败：%v", err)
					break
				}
				trace("gunzip 解开 %d 字节", len(text))
				data = text
				continue
			}
			trace("不是 gzip 头部，停止解包")
			data = string(decoded)
			break
		}

		if strings.HasPrefix(strings.ToLower(data), "data:") {
			comma := strings.IndexByte(data, ',')
			if comma < 0 {
				trace("data URI 缺少逗号，停止")
				break
			}
			header := strings.ToLower(data[:comma])
			payload := data[comma+1:]

			if strings.Contains(header, ";base64") {
				decoded, err := decodeBase64Loose(payload)
				if err != nil {
					trace("data URI base64 解码失败：%v", err)
					break
				}
				trace("data URI 解开 %d 字节", len(decoded))
				data = string(decoded)
				continue
			}
			trace("非 base64 data URI，原样输出")
			break
		}

		trace("未识别的格式，停止")
		break
	}

	trace("最终结果：%d 字节", len(data))
	return []byte(data)
}

// runDecodeRaw 原始数据解码提取（modeRegistry 的 decode 模式）。
// 输入走 paths.go 的约定：上传的原始文本落盘为 input.json，结果写入 out/output.json。
func runDecodeRaw() {
	srcPath := resolveInAppDir(sourceFileName)
	outPath := resolveOutputPath(outputFileName)

	ensureFileExists(srcPath, "待解码文件")

	raw, err := os.ReadFile(srcPath)
	if err != nil {
		exitf("读取文件失败：%v", err)
	}

	outBytes := decodeRawData(raw, func(format string, args ...interface{}) {
		fmt.Printf(format, args...)
	})
	var pretty bytes.Buffer
	if err := json.Indent(&pretty, outBytes, "", "  "); err == nil {
		outBytes = pretty.Bytes()
		fmt.Println("结果已是合法 JSON，已格式化输出")
	} else {
		fmt.Println("结果不是合法 JSON，按原文输出")
	}

	if err := os.WriteFile(outPath, outBytes, 0644); err != nil {
		exitf("写出文件失败：%v", err)
	}
	fmt.Printf("已写入：%s（%d 字节）\n", outPath, len(outBytes))
}
