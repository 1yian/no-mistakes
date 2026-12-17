package git

import (
	"bytes"
	"context"
	"io"
	"os/exec"
	"strings"

	"github.com/kunchenguid/no-mistakes/internal/shellenv"
	"github.com/kunchenguid/no-mistakes/internal/winproc"
)

type boundedOutput struct {
	buf   bytes.Buffer
	limit int
}

func (b *boundedOutput) Write(p []byte) (int, error) {
	if len(p) > b.limit-b.buf.Len() {
		return 0, io.ErrShortWrite
	}
	return b.buf.Write(p)
}

func ReadWorktree(ctx context.Context, dir string, limit int, input string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	cmd.Env = nonInteractiveEnvForContext(ctx, dir)
	cmd.Stdin = strings.NewReader(input)
	out := &boundedOutput{limit: limit}
	cmd.Stdout = out
	winproc.Harden(cmd)
	shellenv.ConfigureShellCommand(cmd)
	if err := shellenv.RunShellCommand(cmd); err != nil {
		return nil, err
	}
	return out.buf.Bytes(), nil
}
