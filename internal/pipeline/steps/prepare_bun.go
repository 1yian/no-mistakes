package steps

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/kunchenguid/no-mistakes/internal/git"
	"github.com/kunchenguid/no-mistakes/internal/pipeline"
)

type bunPreparation struct {
	key     string
	modules string
	shared  bool
}

func planBunPreparation(sctx *pipeline.StepContext) (*bunPreparation, error) {
	version, status, err := runStepShellCommand(sctx, "bun --version")
	if err != nil || status != 0 || strings.TrimSpace(version) == "" {
		return nil, fmt.Errorf("cannot determine Bun version (exit %d): %v", status, err)
	}
	inputs := []string{"package.json", "bun.lock", "bun.lockb", ".npmrc", "bunfig.toml", "patches"}
	for _, name := range inputs {
		info, err := os.Lstat(filepath.Join(sctx.WorkDir, name))
		if os.IsNotExist(err) {
			continue
		}
		if err != nil || (!info.Mode().IsRegular() && !(name == "patches" && info.IsDir())) {
			return nil, fmt.Errorf("unsupported Bun input %s", name)
		}
	}
	raw, err := git.ReadWorktree(sctx.Ctx, sctx.WorkDir, 1<<20, "", "show", "HEAD:package.json")
	var manifest struct {
		Workspaces json.RawMessage   `json:"workspaces"`
		Patches    map[string]string `json:"patchedDependencies"`
	}
	if err != nil || json.Unmarshal(raw, &manifest) != nil || manifest.Workspaces != nil {
		return nil, fmt.Errorf("private Bun preparation requires a tracked single-package manifest")
	}
	for _, file := range manifest.Patches {
		if !filepath.IsLocal(file) || !strings.HasPrefix(filepath.ToSlash(filepath.Clean(file)), "patches/") {
			return nil, fmt.Errorf("Bun patches must be under patches/")
		}
	}
	tree := func(ref string) (string, error) {
		return git.Run(sctx.Ctx, sctx.WorkDir, append([]string{"ls-tree", "-rz", ref, "--"}, inputs...)...)
	}
	head, err := tree("HEAD")
	if err != nil {
		return nil, err
	}
	if !strings.Contains(head, "\tbun.lock\x00") && !strings.Contains(head, "\tbun.lockb\x00") {
		return nil, fmt.Errorf("private Bun preparation requires a tracked lockfile")
	}
	if strings.Contains(head, "120000 blob ") {
		return nil, fmt.Errorf("Bun preparation inputs may not be symlinks")
	}
	trusted, err := tree(sctx.Config.TrustedConfigSHA)
	share := err == nil && trusted == head && isFullGitObjectID(sctx.Config.TrustedConfigSHA)
	dirty, err := git.Run(sctx.Ctx, sctx.WorkDir, append([]string{"status", "--porcelain", "--ignored", "--"}, inputs...)...)
	if err != nil || dirty != "" {
		return nil, fmt.Errorf("frozen Bun preparation requires clean dependency inputs: %v", err)
	}
	modules := filepath.Join(sctx.WorkDir, "node_modules")
	if info, err := os.Lstat(modules); !os.IsNotExist(err) && (err != nil || !info.IsDir()) {
		return nil, fmt.Errorf("node_modules must be a private directory")
	}
	key := fmt.Sprintf("%x", sha256.Sum256([]byte(strings.Join([]string{sctx.Repo.ID, runtime.GOOS, runtime.GOARCH, strings.TrimSpace(version), head}, "\x00"))))
	return &bunPreparation{key: key, modules: modules, shared: share}, nil
}

func (b *bunPreparation) installed() bool {
	info, err := os.Lstat(b.modules)
	return err == nil && info.IsDir()
}

func (b *bunPreparation) install(sctx *pipeline.StepContext, cmd string) (string, int, error) {
	root := filepath.Join(sctx.GateDir, "no-mistakes-bun")
	if err := os.MkdirAll(root, 0700); err != nil {
		return "", -1, err
	}
	if info, err := os.Lstat(root); err != nil || !info.IsDir() {
		return "", -1, fmt.Errorf("private Bun cache must be a directory")
	}
	run := func(dir string) (string, int, error) {
		child := *sctx
		child.Env = append(append([]string(nil), sctx.Env...), "BUN_INSTALL_CACHE_DIR="+dir)
		return runRepositoryCommand(&child, "prepare", cmd)
	}
	if b.shared {
		dir := filepath.Join(root, b.key)
		if info, err := os.Lstat(dir); os.IsNotExist(err) || (err == nil && info.IsDir()) {
			if info != nil {
				sctx.Log("reusing private Bun package cache")
			} else {
				sctx.Log("warming private Bun package cache")
			}
			out, code, err := run(dir)
			if err != nil || sctx.Ctx.Err() != nil {
				return out, code, err
			}
			if code == 0 && b.installed() {
				now := time.Now()
				_ = os.Chtimes(dir, now, now)
				entries, _ := os.ReadDir(root)
				for _, entry := range entries {
					if entry.IsDir() && len(entry.Name()) == 64 && entry.Name() != b.key {
						if info, err := entry.Info(); err == nil && now.Sub(info.ModTime()) > 7*24*time.Hour {
							_ = os.RemoveAll(filepath.Join(root, entry.Name()))
						}
					}
				}
				return out, code, nil
			}
			sctx.Log("private Bun cache did not yield a usable install; retrying cold")
		}
	}
	dir, err := os.MkdirTemp(root, "cold-")
	if err != nil {
		return "", -1, err
	}
	defer os.RemoveAll(dir)
	out, code, err := run(dir)
	if err == nil && code == 0 && !b.installed() {
		err = fmt.Errorf("Bun did not produce a private node_modules directory")
	}
	return out, code, err
}
