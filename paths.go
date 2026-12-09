package main

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
)

const outputDirName = "out"

const (
	sourceFileName   = "input.json"
	templateFileName = "template.json"
	outputFileName   = "output.json"
)

// serving 为 true 表示运行在 Web 服务里：业务错误必须以 panic 形式交回 HTTP handler，
// 绝不能 os.Exit，否则一次失败的转换会把整个服务进程带走。
var serving bool

// fatalErr 携带面向用户的错误文案。
type fatalErr struct{ msg string }

func (e fatalErr) Error() string { return e.msg }

// workDir 非空时（Web 模式的一次转换），数据文件 input.json / template.json 与输出目录
// out/ 都解析到该临时目录；config 目录不受影响，仍是 exe 旁的持久配置。
// 所有转换都在 convMu 保护下串行执行，因此这个包级变量是安全的。
var workDir string

// ----------------------------------------------------------------------
// 统一退出出口：进程内所有终止路径都走这里，
// 保证双击 exe 运行时提示信息不会随窗口关闭而一闪而过。
// ----------------------------------------------------------------------

// stdinReader 全局共用的标准输入读取器。
// bufio.Reader 会预读缓冲，菜单选择与退出等待若各自 new 会互相吃掉输入，因此只保留这一个实例。
var stdinReader = bufio.NewReader(os.Stdin)

// pauseDone 保证一次进程生命周期内只等待一次回车。
var pauseDone bool

// interactiveInput 判断标准输入是否为终端：双击 exe、命令行直接运行都算；
// 输入被管道或重定向时返回 false，避免脚本 / CI 调用卡在等待回车上。
func interactiveInput() bool {
	fi, err := os.Stdin.Stat()
	if err != nil {
		return false
	}
	return fi.Mode()&os.ModeCharDevice != 0
}

// readLine 从共用的标准输入读取一行。
func readLine() (string, error) {
	return stdinReader.ReadString('\n')
}

// waitForEnter 退出前等待用户回车；非交互环境或已等待过则直接返回。
func waitForEnter() {
	if pauseDone || !interactiveInput() {
		return
	}
	pauseDone = true
	fmt.Print("\n按回车键退出...")
	_, _ = readLine()
}

// exitWithPause 统一退出出口：先等待回车，再结束进程。
// os.Exit 不会执行 defer，所以任何需要提前结束的流程都必须经此函数，而不是直接调用 os.Exit。
func exitWithPause(code int) {
	waitForEnter()
	os.Exit(code)
}

// exitf 向 stderr 打印一行错误，然后走统一退出出口（退出码 1）。
// Web 模式下改为 panic，由 handler 的 recover 转成接口错误响应。
func exitf(format string, a ...interface{}) {
	msg := fmt.Sprintf(format, a...)
	if serving {
		panic(fatalErr{msg: msg})
	}
	fmt.Fprintln(os.Stderr, msg)
	exitWithPause(1)
}

// appDir 返回可执行程序自身所在目录；获取失败时回退到当前工作目录。
// 该实现基于 os.Executable()，Windows/Linux/macOS 均适用。
func appDir() string {
	exe, err := os.Executable()
	if err != nil {
		if wd, werr := os.Getwd(); werr == nil {
			return wd
		}
		return "."
	}
	return filepath.Dir(exe)
}

// isDataFile 判断是否为随请求变化的数据文件（而非持久配置）。
func isDataFile(rel string) bool {
	switch filepath.Base(rel) {
	case sourceFileName, templateFileName:
		return true
	}
	return false
}

// dataBase 数据文件与输出目录的归属根目录：Web 模式为本次请求的临时目录，
// 命令行模式为可执行程序所在目录。
func dataBase() string {
	if workDir != "" {
		return workDir
	}
	return appDir()
}

// resolveInAppDir 把相对路径解析到数据根目录下；config 之类的持久配置始终解析到 exe 目录。
// 绝对路径原样返回。
func resolveInAppDir(rel string) string {
	if rel == "" {
		return rel
	}
	if filepath.IsAbs(rel) {
		return rel
	}
	if workDir != "" && isDataFile(rel) {
		return filepath.Join(workDir, rel)
	}
	return filepath.Join(appDir(), rel)
}

// fileExists 判断文件是否存在。
func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// resolveOutputPath 生成输出文件路径，父目录不存在时递归创建。
func resolveOutputPath(fileName string) string {
	dir := filepath.Join(dataBase(), outputDirName)
	if err := os.MkdirAll(dir, 0755); err != nil { // 目录已存在不报错；不存在则递归创建
		exitf("创建输出目录失败: %v", err)
	}
	return filepath.Join(dir, filepath.Base(fileName))
}

// outputPath 供 Web 层读取本次转换结果。
func outputPath(fileName string) string {
	return filepath.Join(dataBase(), outputDirName, filepath.Base(fileName))
}

// ensureFileExists 文件不存在时打印友好提示，并走统一退出出口。
func ensureFileExists(path, desc string) {
	if !fileExists(path) {
		msg := fmt.Sprintf("缺少%s：%s", desc, filepath.Base(path))
		if serving {
			panic(fatalErr{msg: msg})
		}
		fmt.Println(msg)
		fmt.Printf("请把该文件放到可执行程序所在目录：\n  %s\n", appDir())
		exitWithPause(1)
	}
}
