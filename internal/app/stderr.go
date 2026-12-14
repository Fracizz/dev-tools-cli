package app

import (
	"io"
	"os"
)

// stderr 单独抽出来，便于测试替换。
var stderr io.Writer = os.Stderr

// SetStderr 替换告警输出目标。
func SetStderr(w io.Writer) { stderr = w }
