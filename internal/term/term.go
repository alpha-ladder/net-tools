// Package term 处理登录前的 PTY 交互：banner、用户名读取、密码 mask 输入。
//
// 这一阶段所有 IO 在宿主 PTY 上直接发生，不经过 PTY master/slave 包装。
// 密码字符通过手动关闭 echo 后逐字符读入并回显 '*'，cast 录制器在外层
// 只录 'o' 帧，因此 cast 中只看到 "Password: ***"，不含明文。
package term

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"golang.org/x/term"
)

// ErrInterrupted 用户在 mask 输入时按 Ctrl-C。
var ErrInterrupted = errors.New("interrupted")

// PrintBanner 打印登录前的极简横幅。
func PrintBanner(version string) {
	fmt.Printf("net-tools %s\r\n", version)
}

// PrintLoginOK 打印登录成功后的工具清单与退出说明。
func PrintLoginOK(sessionID string, tools []string) {
	fmt.Printf("\r\n会话: %s\r\n", sessionID)
	fmt.Printf("可用: %s\r\n", strings.Join(tools, "  "))
	fmt.Printf("exit / Ctrl-D 退出\r\n\r\n")
}

// PrintExitMessage 打印退出后的回放链接。
func PrintExitMessage(replayURL string) {
	fmt.Printf("\r\n回放: %s\r\n", replayURL)
}

// ReadUsername 从 stdin 读取一行用户名（行 echo，正常显示）。
func ReadUsername(prompt string) (string, error) {
	fmt.Print(prompt)
	r := bufio.NewReader(os.Stdin)
	line, err := r.ReadString('\n')
	if err != nil && err != io.EOF {
		return "", err
	}
	return strings.TrimSpace(line), nil
}

// ReadPasswordMasked 关闭 stdin echo，逐字符读入并回显 '*'。
//
// 设计：cast 录制只录 'o' 帧（output 即程序回显），用户敲键的 stdin
// 字节不录，所以 cast 中只看到 "Password: ********\r\n"，无明文密码。
func ReadPasswordMasked(prompt string) (string, error) {
	fmt.Print(prompt)
	fd := int(os.Stdin.Fd())

	oldState, err := term.MakeRaw(fd)
	if err != nil {
		return "", fmt.Errorf("term.MakeRaw: %w", err)
	}
	defer term.Restore(fd, oldState)

	var pwd []byte
	buf := make([]byte, 1)
	for {
		n, err := os.Stdin.Read(buf)
		if err != nil {
			return "", err
		}
		if n == 0 {
			continue
		}
		c := buf[0]
		switch {
		case c == '\r' || c == '\n':
			fmt.Print("\r\n")
			return string(pwd), nil
		case c == 0x7f || c == 0x08: // backspace / DEL
			if len(pwd) > 0 {
				pwd = pwd[:len(pwd)-1]
				fmt.Print("\b \b")
			}
		case c == 0x03: // Ctrl+C
			fmt.Print("\r\n")
			return "", ErrInterrupted
		case c == 0x04: // Ctrl+D
			fmt.Print("\r\n")
			return "", io.EOF
		case c < 0x20:
			// 忽略其他控制符
		default:
			pwd = append(pwd, c)
			fmt.Print("*")
		}
	}
}
