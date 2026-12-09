package main

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// 2D 场景画布转换所用的目标模板：编译进 exe，运维不需要上传、也不需要带这个文件。
// 更换模板的流程：覆盖 assets\device_template.json -> 重新 go build -> 替换 exe。
//
//go:embed assets/device_template.json
var embeddedDeviceTemplateJSON string

// templatePlaceholderMarker 占位骨架模板的标记串，用于发现「忘了替换」就发版。
const templatePlaceholderMarker = "__PLACEHOLDER__"

// embeddedTemplateAssetPath 模板源文件位置（相对仓库根目录），仅用于提示文字。
var embeddedTemplateAssetPath = filepath.Join("assets", "device_template.json")

// embeddedTemplateBytes 内置模板内容；顺带兼容用记事本另存为时可能带上的 UTF-8 BOM。
func embeddedTemplateBytes() []byte {
	return []byte(strings.TrimPrefix(embeddedDeviceTemplateJSON, "\ufeff"))
}

// embeddedTemplateIsPlaceholder 内置的是否还是仓库里那份最小骨架。
func embeddedTemplateIsPlaceholder() bool {
	return bytes.Contains(embeddedTemplateBytes(), []byte(templatePlaceholderMarker))
}

// embeddedTemplateCheck 校验内置模板可被现有转换逻辑使用：
// 非占位骨架、合法 JSON、且具备 runDevice 需要的 option.pc.bg 三层结构。
func embeddedTemplateCheck() error {
	b := embeddedTemplateBytes()
	if len(bytes.TrimSpace(b)) == 0 {
		return fmt.Errorf("内置目标模板为空，请检查 %s", embeddedTemplateAssetPath)
	}
	if embeddedTemplateIsPlaceholder() {
		return fmt.Errorf("内置的仍是占位骨架模板：请把真实画布模板另存为 %s 后重新编译打包", embeddedTemplateAssetPath)
	}
	var v map[string]interface{}
	if err := json.Unmarshal(b, &v); err != nil {
		return fmt.Errorf("内置目标模板不是合法 JSON: %w", err)
	}
	option, ok := v["option"].(map[string]interface{})
	if !ok {
		return errors.New("内置目标模板缺少 option 对象")
	}
	pc, ok := option["pc"].(map[string]interface{})
	if !ok {
		return errors.New("内置目标模板缺少 option.pc 对象")
	}
	if _, ok := pc["bg"].(map[string]interface{}); !ok {
		return errors.New("内置目标模板缺少 option.pc.bg 对象")
	}
	return nil
}

// embeddedTemplateSizeKB 内置模板体积（KB，向上取整），仅用于提示。
func embeddedTemplateSizeKB() int64 {
	return (int64(len(embeddedTemplateBytes())) + 1023) / 1024
}

// embeddedTemplateNote 面向运维的一句话说明；模板不可用时以「内置目标模板不可用：」开头。
func embeddedTemplateNote() string {
	if err := embeddedTemplateCheck(); err != nil {
		return "内置目标模板不可用：" + err.Error()
	}
	return fmt.Sprintf("目标模板已编译进程序（源文件 %s，约 %d KB），无需上传；更换模板请替换该文件后重新打包",
		embeddedTemplateAssetPath, embeddedTemplateSizeKB())
}

// embeddedTemplateReady 内置模板是否可直接用于转换。
func embeddedTemplateReady() bool { return embeddedTemplateCheck() == nil }

// materializeEmbeddedTemplateForCLI 命令行模式下把内置模板写到 exe 旁的 template.json，
// 使命令行与网页使用完全相同的模板内容 —— runDevice 的读取方式保持原样，无需改动转换逻辑。
func materializeEmbeddedTemplateForCLI() error {
	if err := embeddedTemplateCheck(); err != nil {
		return err
	}
	dst := filepath.Join(appDir(), templateFileName)
	if old, err := os.ReadFile(dst); err == nil && !bytes.Equal(old, embeddedTemplateBytes()) {
		fmt.Println("注意：exe 旁的 template.json 与内置模板不一致，已用内置模板覆盖（模板以编译进 exe 的版本为准）")
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0755); err != nil {
		return err
	}
	return os.WriteFile(dst, embeddedTemplateBytes(), 0644)
}
