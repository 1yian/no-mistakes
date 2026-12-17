package steps

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"

	"github.com/kunchenguid/no-mistakes/internal/git"
	"github.com/kunchenguid/no-mistakes/internal/pipeline"
)

type bunPreparation struct {
	key     string
	modules string
	shared  bool
}

var bunRegistrySpec = regexp.MustCompile(`^[A-Za-z0-9*~^<>=|.+ -]+$`)
var bunLockString = regexp.MustCompile(`"(?:[^"\\]|\\.)*"`)
var bunLocalResolution = regexp.MustCompile(`(?i)(^|@)(file:|link:|workspace:|portal:|[./\\]|[a-z]:[/\\])`)

func planBunPreparation(sctx *pipeline.StepContext) (*bunPreparation, error) {
	modules := filepath.Join(sctx.WorkDir, "node_modules")
	if info, err := os.Lstat(modules); !os.IsNotExist(err) && (err != nil || !info.IsDir()) {
		return nil, fmt.Errorf("node_modules must be a private directory")
	}
	cold := &bunPreparation{modules: modules}
	inputs := []string{"package.json", "bun.lock", "bun.lockb", ".npmrc", "bunfig.toml", "patches"}
	for _, name := range inputs {
		info, err := os.Lstat(filepath.Join(sctx.WorkDir, name))
		if os.IsNotExist(err) {
			continue
		}
		if err != nil || (!info.Mode().IsRegular() && !(name == "patches" && info.IsDir())) {
			return cold, nil
		}
	}
	raw, err := git.ReadWorktree(sctx.Ctx, sctx.WorkDir, 1<<20, "", "show", "HEAD:package.json")
	var manifest struct {
		Workspaces           json.RawMessage   `json:"workspaces"`
		Patches              map[string]string `json:"patchedDependencies"`
		Dependencies         map[string]string `json:"dependencies"`
		DevDependencies      map[string]string `json:"devDependencies"`
		OptionalDependencies map[string]string `json:"optionalDependencies"`
		PeerDependencies     map[string]string `json:"peerDependencies"`
		Overrides            map[string]string `json:"overrides"`
		Resolutions          map[string]string `json:"resolutions"`
	}
	if err != nil || json.Unmarshal(raw, &manifest) != nil || manifest.Workspaces != nil {
		return cold, nil
	}
	for _, specs := range []map[string]string{manifest.Dependencies, manifest.DevDependencies, manifest.OptionalDependencies, manifest.PeerDependencies, manifest.Overrides, manifest.Resolutions} {
		for _, spec := range specs {
			if !bunRegistrySpec.MatchString(spec) || bunLocalResolution.MatchString(spec) {
				return cold, nil
			}
		}
	}
	for _, file := range manifest.Patches {
		if !filepath.IsLocal(file) || !strings.HasPrefix(filepath.ToSlash(filepath.Clean(file)), "patches/") {
			return cold, nil
		}
	}
	tree := func(ref string) (string, error) {
		return git.Run(sctx.Ctx, sctx.WorkDir, append([]string{"ls-tree", "-rz", ref, "--"}, inputs...)...)
	}
	head, err := tree("HEAD")
	if err != nil {
		return nil, err
	}
	if !strings.Contains(head, "\tbun.lock\x00") || strings.Contains(head, "\tbun.lockb\x00") {
		return cold, nil
	}
	if strings.Contains(head, "120000 blob ") || strings.Contains(head, "160000 commit ") {
		return cold, nil
	}
	trusted, err := tree(sctx.Config.TrustedConfigSHA)
	share := err == nil && trusted == head && isFullGitObjectID(sctx.Config.TrustedConfigSHA)
	dirty, err := git.Run(sctx.Ctx, sctx.WorkDir, append([]string{"status", "--porcelain", "--ignored", "--"}, inputs...)...)
	if err != nil || dirty != "" {
		return cold, nil
	}
	lock, err := git.ReadWorktree(sctx.Ctx, sctx.WorkDir, 8<<20, "", "show", "HEAD:bun.lock")
	if err != nil || !strings.HasPrefix(strings.TrimSpace(string(lock)), "{") {
		return cold, nil
	}
	for _, token := range bunLockString.FindAll(lock, -1) {
		var value string
		if json.Unmarshal(token, &value) != nil || bunLocalResolution.MatchString(value) {
			return cold, nil
		}
	}
	version, status, err := runStepShellCommand(sctx, "bun --version")
	if err != nil || status != 0 || strings.TrimSpace(version) == "" {
		return nil, fmt.Errorf("cannot determine Bun version (exit %d): %v", status, err)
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
	var dir string
	if b.shared {
		candidate := filepath.Join(root, b.key)
		if info, err := os.Lstat(candidate); os.IsNotExist(err) || (err == nil && info.IsDir()) {
			dir = candidate
			if info == nil {
				sctx.Log("warming private Bun package cache")
			} else {
				sctx.Log("reusing private Bun package cache")
			}
		}
	}
	if dir == "" {
		var err error
		dir, err = os.MkdirTemp(root, "cold-")
		if err != nil {
			return "", -1, err
		}
		defer os.RemoveAll(dir)
	}
	child := *sctx
	child.Env = append(append([]string(nil), sctx.Env...), "BUN_INSTALL_CACHE_DIR="+dir)
	out, code, err := runRepositoryCommand(&child, "prepare", cmd)
	if err == nil && code == 0 && !b.installed() {
		err = fmt.Errorf("Bun did not produce a private node_modules directory")
	}
	return out, code, err
}
