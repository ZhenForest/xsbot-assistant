package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/ZhenForest/xsbot-core/sdk"
)

type importRequest struct {
	Group  string `json:"group"`
	Memory string `json:"memory_json"`
	Token  string `json:"preview_token"`
}

type legacyMemory struct {
	Schema    int      `json:"schema_version"`
	Summary   string   `json:"summary"`
	Completed int      `json:"completed"`
	Attempts  []string `json:"attempts"`
	Rounds    []struct {
		User []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"user"`
		Assistant string `json:"assistant"`
	} `json:"rounds"`
}

var legacyImageMark = regexp.MustCompile(`\[历史图片 [0-9a-f]{32}：若未附带原图则不可用，需重新发送或引用\]`)

func parseImport(arg importRequest) (memoryFile, error) {
	m := emptyMemory()
	if strings.TrimSpace(arg.Memory) == "" {
		return m, errors.New("请提供旧记忆 JSON")
	}
	var old legacyMemory
	if decodeAction(arg.Memory, &old, memoryLimit) != nil || old.Schema != 1 || old.Completed < 0 ||
		old.Rounds == nil || len(old.Rounds) > 1001 || len(old.Attempts) > 128 {
		return m, errors.New("旧记忆格式无效")
	}
	for _, a := range old.Attempts {
		if id, err := strconv.ParseInt(a, 10, 64); err != nil || id == 0 || strconv.FormatInt(id, 10) != a {
			return m, errors.New("旧发送记录定位无效")
		}
	}
	m.Summary = old.Summary
	for i, r := range old.Rounds {
		e := memoryEntry{ID: stableID(fmt.Sprintf("import:%s:%d", arg.Group, i)), Kind: "chat", Assistant: r.Assistant}
		for _, part := range r.User {
			if part.Type != "text" || part.Text == "" {
				return m, errors.New("旧记忆有不支持的内容段")
			}
			e.User = append(e.User, memoryPart{Type: "text", Text: legacyImageMark.ReplaceAllString(part.Text, "[历史图片不可用]")})
		}
		m.Entries = append(m.Entries, e)
	}
	if !validMemory(m) {
		return m, errors.New("旧记忆超限或包含不完整轮次")
	}
	// Keep the same fingerprint as previously imported memory-only snapshots.
	b, err := encode(struct {
		Group  *groupSettings
		Memory memoryFile
	}{Memory: m}, memoryLimit)
	if err != nil {
		return m, err
	}
	digest := sha256.Sum256(b)
	m.Imported = hex.EncodeToString(digest[:])
	return m, nil
}

// Config revision fields and NewGroup also support recovery of journals written by older versions.
type importJournal struct {
	Version      int            `json:"schema_version"`
	Group        string         `json:"group"`
	BeforeConfig string         `json:"before_config"`
	AfterConfig  string         `json:"after_config"`
	BeforeMemory string         `json:"before_memory"`
	NewGroup     *groupSettings `json:"new_group,omitempty"`
	Memory       memoryFile     `json:"memory"`
}

type importChanges struct {
	target       sdk.Target
	configJSON   []byte
	memoryJSON   []byte
	memoryBackup []byte
}

func emptyImportTarget(m memoryFile) bool {
	return m.Imported == "" && len(m.Entries) == 0 && strings.TrimSpace(m.Summary) == ""
}

func (p *assistant) importPath() string { return filepath.Join(p.dir, "import.pending.json") }

func (p *assistant) importSnapshot(ctx context.Context, revision string, arg importRequest, commit bool) (string, error) {
	target, err := groupTarget(arg.Group)
	if err != nil {
		return "", err
	}
	imported, err := parseImport(arg)
	if err != nil {
		return "", err
	}
	p.stateMu.Lock()
	defer p.stateMu.Unlock()
	current, err := p.managementConfig(ctx, revision)
	if err != nil {
		return "", err
	}
	m, _, err := p.readMemory(target)
	if err != nil {
		return "", err
	}
	if m.Imported == imported.Imported {
		return "此快照已导入。", nil
	}
	if !emptyImportTarget(m) {
		return "", errors.New("目标群已有记忆，导入冲突")
	}
	token := stableID("import-confirm:" + arg.Group + ":" + current.Revision + ":" + m.Revision + ":" + imported.Imported)
	if commit && arg.Token != token {
		return "", errors.New("预览已变化，请重新预览")
	}
	if m.Generation == ^uint64(0) {
		return "", errors.New("目标群记忆代次已达上限")
	}
	imported.Revision, imported.Generation = newID(), m.Generation+1
	j := importJournal{Version: 1, Group: arg.Group, BeforeConfig: current.Revision, AfterConfig: current.Revision,
		BeforeMemory: m.Revision, Memory: imported}
	changes, err := p.prepareImport(j, *current)
	if err != nil {
		return "", err
	}
	b, err := encode(j, memoryLimit+configLimit)
	if err != nil {
		return "", err
	}
	if !commit {
		return fmt.Sprintf("目标群 %s 可导入 %d 轮群记忆及 %d 字节摘要。\n预览确认码 %s",
			arg.Group, len(imported.Entries), len(imported.Summary), token), nil
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if err := writeFile(p.importPath(), b); err != nil {
		if errors.Is(err, errUncertainWrite) {
			p.stop()
		}
		return "", errors.New("导入事务无法落盘")
	}
	if err := p.applyImport(changes); err != nil {
		p.stop()
		return "", errors.New("导入中断，插件重启时将核对待完成事务")
	}
	p.invalidateGroup(arg.Group)
	return "已导入群记忆。", nil
}

func (p *assistant) recoverImport() error {
	b, err := readFile(p.importPath(), memoryLimit+configLimit)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	var j importJournal
	if err != nil || sdk.DecodeConfiguration(b, &j) != nil {
		return errors.New("pending import unreadable")
	}
	b, err = readFile(filepath.Join(p.dir, "config.json"), configLimit)
	if err != nil {
		return errors.New("pending import configuration invalid")
	}
	c, err := decodeStoredConfig(b)
	if err != nil || p.validateConfig(&c) != nil {
		return errors.New("pending import configuration invalid")
	}
	changes, err := p.prepareImport(j, c)
	if err != nil || p.applyImport(changes) != nil {
		return errors.New("pending import recovery failed")
	}
	return nil
}

func (p *assistant) prepareImport(j importJournal, c config) (importChanges, error) {
	target, err := groupTarget(j.Group)
	if err != nil || j.Version != 1 || !opaqueID(j.BeforeConfig) || !opaqueID(j.AfterConfig) ||
		j.BeforeMemory != "empty" && !opaqueID(j.BeforeMemory) || !validMemory(j.Memory) ||
		j.Memory.Revision == "empty" || j.Memory.Imported == "" || j.Memory.Generation == 0 ||
		c.Revision != j.BeforeConfig && c.Revision != j.AfterConfig ||
		j.NewGroup == nil && j.AfterConfig != j.BeforeConfig ||
		j.NewGroup != nil && (j.NewGroup.ID != j.Group || j.AfterConfig == j.BeforeConfig) {
		return importChanges{}, errors.New("invalid import transaction")
	}
	if j.NewGroup != nil && c.Revision == j.AfterConfig {
		saved, ok := c.group(j.Group)
		if !ok || saved != *j.NewGroup {
			return importChanges{}, errors.New("import group changed")
		}
	}
	changes := importChanges{target: target}
	if c.Revision != j.AfterConfig {
		if _, exists := c.group(j.Group); exists {
			return importChanges{}, errors.New("import group already exists")
		}
		c.Groups = append(slices.Clone(c.Groups), *j.NewGroup)
		c.Revision = j.AfterConfig
		if err := p.validateConfig(&c); err != nil {
			return importChanges{}, err
		}
		changes.configJSON, err = encode(c, configLimit)
		if err != nil {
			return importChanges{}, errors.New("导入后的群配置超过大小上限")
		}
	}
	current, old, err := p.readMemory(target)
	if err != nil {
		return importChanges{}, err
	}
	if current.Revision != j.Memory.Revision {
		if current.Revision != j.BeforeMemory || !emptyImportTarget(current) || current.Generation+1 != j.Memory.Generation {
			return importChanges{}, errors.New("import memory changed")
		}
		changes.memoryJSON, err = encode(j.Memory, memoryLimit)
		if err != nil {
			return importChanges{}, errors.New("导入后的群记忆超过大小上限")
		}
		changes.memoryBackup = old
	} else if current.Imported != j.Memory.Imported {
		return importChanges{}, errors.New("import memory checksum changed")
	}
	return changes, nil
}

func (p *assistant) applyImport(changes importChanges) error {
	if changes.memoryJSON != nil {
		if err := p.writeMemoryBytes(changes.target, changes.memoryJSON, changes.memoryBackup); err != nil {
			return err
		}
	}
	if changes.configJSON != nil {
		if err := writeFile(filepath.Join(p.dir, "config.json"), changes.configJSON); err != nil {
			return err
		}
	}
	if err := os.Remove(p.importPath()); err != nil {
		return err
	}
	return syncDirectory(p.dir)
}
