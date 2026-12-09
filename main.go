package main

import (
	"flag"
	"fmt"
	"os"
	"runtime/debug"
)

func main() {
	addr := flag.String("addr", defaultAddr, "Web 服务监听地址，端口被占用时自动顺延")
	noBrowser := flag.Bool("no-browser", false, "启动后不自动打开浏览器")
	flag.Parse()

	// bascada-util device —— 保留原命令行用法（exe 同目录的 input.json）
	if rest := flag.Args(); len(rest) > 0 {
		// image 子命令自带参数，不进模式表（模式表的 Run 一律无参、读 workDir）
		if rest[0] == imageModeName {
			os.Exit(runImageMode(rest[1:]))
		}
		if !isMode(rest[0]) {
			fmt.Fprintf(os.Stderr, "未知模式: %s\n\n", rest[0])
			usage()
			os.Exit(1)
		}
		os.Exit(runMode(rest[0]))
	}

	// 不带参数（双击 exe）—— 启动本地网页工具
	if err := serve(*addr, !*noBrowser); err != nil {
		fmt.Fprintf(os.Stderr, "服务启动失败: %v\n", err)
		exitWithPause(1)
	}
}

// runMode 执行一次命令行转换并返回退出码。
// 业务代码里的 panic（如 device 模式字段缺失、类型断言失败）在这里兜底成可读输出。
func runMode(mode string) (code int) {
	defer func() {
		if r := recover(); r != nil {
			fmt.Fprintf(os.Stderr, "\n程序异常终止: %v\n%s\n", r, debug.Stack())
			code = 2
		}
		waitForEnter() // 双击运行窗口不会一闪而过
	}()

	m := findMode(mode)
	if m == nil {
		fmt.Fprintf(os.Stderr, "未知模式: %s\n\n", mode)
		usage()
		return 1
	}

	// 模板内置的模式：命令行同样用编译进 exe 的模板，保证与网页结果一致
	if m.usesEmbeddedTemplate() {
		if err := materializeEmbeddedTemplateForCLI(); err != nil {
			fmt.Fprintf(os.Stderr, "%v\n", err)
			return 2
		}
	}

	m.Run()
	return 0
}

// isMode 判断是否为受支持的模式名。
func isMode(name string) bool { return findMode(name) != nil }

func usage() {
	fmt.Println("用法:")
	fmt.Println("  bascada-util.exe                      启动网页工具并自动打开浏览器")
	fmt.Println("  bascada-util.exe <模式>               命令行转换，读取 exe 同目录 input.json")
	fmt.Println("  bascada-util.exe image -i x.json      只提取旧 JSON 里 imagePool 的 SVG 图片")
	fmt.Println("  bascada-util.exe -no-browser          启动网页工具但不自动打开浏览器")
	fmt.Println("  bascada-util.exe -addr 0.0.0.0:9000   改监听地址（无鉴权，注意暴露范围）")
	fmt.Println()
	fmt.Println("模式:")
	for _, m := range modeRegistry {
		src := "模板需上传"
		switch m.Template {
		case tplSourceEmbedded:
			src = "模板已内置于 exe"
		case tplSourceNone:
			src = "无需模板"
		}
		fmt.Printf("  %-8s %s（%s）\n", m.Name, m.Label, src)
	}
	fmt.Println()
	fmt.Println("配置目录: exe 同目录下的 config/，缺失文件会自动生成默认值")
	fmt.Println("画布模板: 编译进 exe，更换请覆盖 assets/device_template.json 后重新打包")
	fmt.Println("图片目录: device 转换会自动解压 imagePool 到 exe 同目录下的 bascada/2d")
}
