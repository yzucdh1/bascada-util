// D:\goproject\bascada-util\cmd\decode_raw\main.go
package main

import (
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"fmt"
	"io"
	"os"
	"strings"
)

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintf(os.Stderr, "用法: %s <输入文件> [输出文件]\n", os.Args[0])
		os.Exit(1)
	}
	inPath := os.Args[1]
	outPath := ""
	if len(os.Args) >= 3 {
		outPath = os.Args[2]
	}

	raw, err := os.ReadFile(inPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "读取文件失败: %v\n", err)
		os.Exit(1)
	}

	data := strings.TrimSpace(string(raw))
	fmt.Printf("输入大小: %d 字节\n", len(data))
	fmt.Printf("前 40 字符: %q\n", truncate(data, 40))

	depth := 0
	const maxDepth = 20

	for depth < maxDepth {
		depth++
		fmt.Printf("\n--- 第 %d 层 ---\n", depth)
		fmt.Printf("  前 40 字符: %q\n", truncate(data, 40))

		if strings.HasPrefix(data, "H4sI") || strings.HasPrefix(data, "h4si") {
			decoded, err := decodeBase64Loose(data)
			if err != nil {
				fmt.Printf("  base64 解码失败: %v\n", err)
				break
			}
			fmt.Printf("  base64 解开 %d 字节, 头部: % x\n", len(decoded), head(decoded, 4))

			if len(decoded) >= 2 && decoded[0] == 0x1f && decoded[1] == 0x8b {
				text, err := gunzipText(decoded)
				if err != nil {
					fmt.Printf("  gunzip 失败: %v\n", err)
					break
				}
				fmt.Printf("  gunzip 解开 %d 字节\n", len(text))
				data = text
				continue
			}
			fmt.Printf("  不是 gzip 头部，停止解包\n")
			data = string(decoded)
			break
		}

		if strings.HasPrefix(strings.ToLower(data), "data:") {
			fmt.Printf("  检测到 data URI，尝试解析\n")
			comma := strings.IndexByte(data, ',')
			if comma < 0 {
				fmt.Printf("  data URI 缺少逗号，停止\n")
				break
			}
			header := strings.ToLower(data[:comma])
			payload := data[comma+1:]
			fmt.Printf("  header: %q\n", truncate(header, 80))

			if strings.Contains(header, ";base64") {
				decoded, err := decodeBase64Loose(payload)
				if err != nil {
					fmt.Printf("  data URI base64 解码失败: %v\n", err)
					break
				}
				fmt.Printf("  解开 %d 字节\n", len(decoded))
				data = string(decoded)
				continue
			}
			fmt.Printf("  非 base64 data URI，原样输出\n")
			break
		}

		fmt.Printf("  未识别的格式，停止\n")
		break
	}

	fmt.Printf("\n=== 最终结果: %d 字节 ===\n", len(data))
	fmt.Printf("前 200 字符:\n%s\n", truncate(data, 200))

	if outPath == "" {
		outPath = inPath + ".decoded"
	}
	if err := os.WriteFile(outPath, []byte(data), 0644); err != nil {
		fmt.Fprintf(os.Stderr, "写入输出文件失败: %v\n", err)
		os.Exit(1)
	}
	fmt.Printf("\n已写入: %s\n", outPath)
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

func decodeBase64Loose(s string) ([]byte, error) {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == ' ' || c == '\t' || c == '\r' || c == '\n' {
			continue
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
