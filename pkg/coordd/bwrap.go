package coordd

import (
	"path/filepath"
	"strings"
)

func buildBwrapArgs(rootDir, cwd string, argv []string, requested RuntimeProfile, dieWithParent bool) []string {
	args := make([]string, 0, len(argv)+16)
	if dieWithParent {
		args = append(args, "--die-with-parent")
	}
	args = append(args,
		"--new-session",
		"--ro-bind", "/", "/",
		"--proc", "/proc",
		"--dev", "/dev",
		"--tmpfs", "/tmp",
	)
	if requested.Network == NetworkDeny {
		args = append(args, "--unshare-net")
	}
	if rootDir != "" {
		switch requested.FilesystemScope {
		case FilesystemScopeRepoRW:
			args = append(args, "--bind", rootDir, rootDir)
		case FilesystemScopeRepoRO:
			args = append(args, "--ro-bind", rootDir, rootDir)
		}
	}
	if cwd != "" {
		if rootDir != "" {
			if rel, relErr := filepath.Rel(rootDir, cwd); relErr == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				args = append(args, "--chdir", cwd)
			} else {
				args = append(args, "--chdir", rootDir)
			}
		} else {
			args = append(args, "--chdir", cwd)
		}
	}
	args = append(args, "--")
	args = append(args, argv...)
	return args
}

type bwrapScopedOverlayConfig struct {
	BaseRootDir      string
	Cwd              string
	UpperDir         string
	WorkDir          string
	UseKernelOverlay bool
	BindMounts       [][2]string
	ROMaskPaths      []string
	Command          []string
	Profile          RuntimeProfile
	DieWithParent    bool
}

func buildBwrapScopedOverlayArgs(cfg bwrapScopedOverlayConfig) []string {
	args := make([]string, 0, len(cfg.Command)+len(cfg.BindMounts)*3+len(cfg.ROMaskPaths)*3+24)
	if cfg.DieWithParent {
		args = append(args, "--die-with-parent")
	}
	args = append(args,
		"--new-session",
		"--ro-bind", "/", "/",
		"--proc", "/proc",
		"--dev", "/dev",
		"--tmpfs", "/tmp",
	)
	if cfg.Profile.Network == NetworkDeny {
		args = append(args, "--unshare-net")
	}
	if cfg.BaseRootDir != "" {
		if cfg.UseKernelOverlay {
			args = append(args,
				"--overlay-src", cfg.BaseRootDir,
				"--overlay", cfg.UpperDir, cfg.WorkDir, cfg.BaseRootDir,
			)
			for _, maskPath := range cfg.ROMaskPaths {
				args = append(args, "--ro-bind", maskPath, maskPath)
			}
		} else {
			args = append(args, "--ro-bind", cfg.BaseRootDir, cfg.BaseRootDir)
			for _, bm := range cfg.BindMounts {
				args = append(args, "--bind", bm[0], bm[1])
			}
			for _, maskPath := range cfg.ROMaskPaths {
				args = append(args, "--ro-bind", maskPath, maskPath)
			}
		}
	}
	cwd := cfg.Cwd
	if cwd == "" {
		cwd = cfg.BaseRootDir
	}
	if cwd != "" {
		if cfg.BaseRootDir != "" {
			if rel, relErr := filepath.Rel(cfg.BaseRootDir, cwd); relErr == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				args = append(args, "--chdir", cwd)
			} else {
				args = append(args, "--chdir", cfg.BaseRootDir)
			}
		} else {
			args = append(args, "--chdir", cwd)
		}
	}
	args = append(args, "--")
	args = append(args, cfg.Command...)
	return args
}
