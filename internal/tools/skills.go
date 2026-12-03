package tools

import (
	"fmt"
	"path/filepath"
	"strings"
)

const workdirReference = "${KHA_WORKDIR}"

func resolveWorkdirPath(filePath, workdir string) (string, error) {
	if filePath == "" || workdir == "" || filepath.IsAbs(filePath) {
		return filePath, nil
	}
	if filePath == workdirReference {
		return workdir, nil
	}
	relative := filepath.FromSlash(strings.TrimPrefix(filePath, workdirReference+"/"))
	if relative != "" && !filepath.IsLocal(relative) {
		return "", fmt.Errorf("workdir path escapes its root: %q", filePath)
	}
	return filepath.Join(workdir, relative), nil
}
