package filestore

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rulego/rulego/api/types"
	"github.com/rulego/rulego/server/config"
	"github.com/rulego/rulego/server/internal/constants"
	"github.com/rulego/rulego/server/internal/utils/file"
	"github.com/rulego/rulego/server/model"
	"github.com/rulego/rulego/server/store"
	"github.com/rulego/rulego/utils/fs"
	"github.com/rulego/rulego/utils/str"
)

// RuleStore 基于文件系统的规则链存储实现。
// 使用 JSON 文件存储规则链定义，并维护索引文件加速列表查询。
type RuleStore struct {
	config   config.Config
	username string
	index    RuleIndex
	sync.RWMutex
	// lastReconcileAt 上次对账时间：reconcile 为全目录递归扫描，
	// 每次列表都跑会放大大目录下的延迟；对账只为兜住手工改文件，
	// 节流到 10s 一次，索引在自身写路径上始终是即时的
	lastReconcileAt atomic.Value
}

func (d *RuleStore) lastReconcileTime() time.Time {
	if v, ok := d.lastReconcileAt.Load().(time.Time); ok {
		return v
	}
	return time.Time{}
}

func (d *RuleStore) setLastReconcileTime(t time.Time) {
	d.lastReconcileAt.Store(t)
}

// RuleIndex 规则链索引，仅包含必要元数据用于快速列表查询
type RuleIndex struct {
	Rules map[string]RuleMeta `json:"rules"`
	// SchemaVersion 索引结构版本。新增摘要字段时 +1，旧版本索引触发一次性全量重扫回填
	SchemaVersion int `json:"v,omitempty"`
}

// ruleIndexSchemaVersion 当前索引结构版本（v2 起含 Description/Message/FirstEndpointType/MTime；v3 起含 Agent；v4 起含 Instances；v5 起含 VarKeys）
const ruleIndexSchemaVersion = 5

// RuleMeta 规则链元数据
type RuleMeta struct {
	Name        string `json:"name"`
	ID          string `json:"id"`
	Root        bool   `json:"root"`
	Disabled    bool   `json:"disabled"`
	UpdateTime  string `json:"updateTime"`
	Category    string `json:"category"`
	SystemAgent bool   `json:"systemAgent"`
	// Description/Message 列表摘要 additionalInfo 字段（管理页描述、启停信息）
	Description string `json:"description,omitempty"`
	Message     string `json:"message,omitempty"`
	// FirstEndpointType 第一个 endpoint 的组件类型（管理页触发器图标/文案）
	FirstEndpointType string `json:"firstEndpointType,omitempty"`
	// Agent 含 ai/agent 节点（列表摘要供前端露出智能体标记与对话入口）
	Agent bool `json:"agent,omitempty"`
	// MTime DSL 文件 mtime（UnixNano）。reconcile 据此识别被绕过 API 覆写的文件。
	MTime int64 `json:"mtime,omitempty"`
	// Instances 实例摘要（多实例链的列表标记与树内子级数据源）
	Instances []model.InstanceMeta `json:"instances,omitempty"`
	// VarKeys 链配置里声明过的变量键（不含值）。列表据此标出「声明了参数、可按组实例化」的模板链
	VarKeys []string `json:"varKeys,omitempty"`
}

// NewRuleStore 创建规则链文件存储。
// 如果索引文件不存在，会自动扫描规则链文件重建索引；
// 索引结构版本落后时全量重扫回填新字段；其余情况做一次磁盘对账（reconcile），
// 把绕过 API 的变更（手动上传/覆写/删除的 DSL 文件）同步进索引。
func NewRuleStore(cfg config.Config, username string) (*RuleStore, error) {
	store := &RuleStore{
		config:   cfg,
		username: username,
		index:    RuleIndex{Rules: make(map[string]RuleMeta)},
	}

	indexPath := store.getIndexPath()
	if _, err := os.Stat(indexPath); errors.Is(err, os.ErrNotExist) {
		return store, store.rebuildIndex()
	} else if err != nil {
		return nil, err
	}
	if err := store.loadIndex(indexPath); err != nil {
		// 索引损坏（如崩溃时的半写）降级为从 DSL 文件重建，而不是让整个用户存储不可用
		if err := store.rebuildIndex(); err != nil {
			return nil, err
		}
	}
	if store.index.Rules == nil {
		store.index.Rules = make(map[string]RuleMeta)
	}
	if store.index.SchemaVersion < ruleIndexSchemaVersion {
		if err := store.rebuildIndex(); err != nil {
			return nil, err
		}
	} else if err := store.reconcileIndex(); err != nil {
		return nil, err
	}

	return store, nil
}

// Save 保存规则链定义到文件并更新索引。
// 分类变更会使落盘路径变化，写完新位置后删除旧位置的文件，
// 否则同 id 双份并存、索引裁决不明（旧副本会把列表/对账带回旧分类）。
func (d *RuleStore) Save(username, chainId string, def []byte) error {
	if !constants.IsSafeId(chainId) {
		return errors.New("invalid chain id")
	}
	// 写操作后允许立即对账：分类归位产生的旧位置残留文件靠对账清除
	d.setLastReconcileTime(time.Time{})
	var ruleChain types.RuleChain
	if err := json.Unmarshal(def, &ruleChain); err != nil {
		return err
	}
	oldCategory := d.getCategory(chainId)
	filePath, err := d.saveRuleChain(username, chainId, def)
	if err != nil {
		return err
	}
	if oldCategory != "" {
		if newCategory, ok := ruleChain.RuleChain.GetAdditionalInfo(constants.KeyCategory); ok {
			if c := strings.TrimSpace(str.ToString(newCategory)); c != oldCategory {
				_ = os.Remove(d.chainFilePath(username, chainId, oldCategory))
			}
		}
	}
	d.createIndex(ruleChain, fileModTime(filePath))
	return d.saveIndex(d.getIndexPath())
}

// Get 获取规则链原始 JSON 数据。
// 文件路径按索引反查的分类目录拼接；读不到时先做一次磁盘对账再重试，
// 覆盖手动上传后未经过任何列表请求就直接按 id 访问的场景。
func (d *RuleStore) Get(username, chainId string) ([]byte, error) {
	if !constants.IsSafeId(chainId) {
		return nil, errors.New("invalid chain id")
	}
	data, err := d.readChainFile(username, chainId)
	if err != nil {
		if reconcileErr := d.reconcileIndex(); reconcileErr == nil {
			data, err = d.readChainFile(username, chainId)
		}
	}
	return data, err
}

func (d *RuleStore) readChainFile(username, chainId string) ([]byte, error) {
	category := d.getCategory(chainId)
	if !isSafeCategory(category) {
		return nil, errors.New("invalid category")
	}
	// 索引分类可能与文件实际位置不一致（启用分类前保存的旧文件、手动挪动），
	// 分类路径读不到时回退根目录
	if data, err := os.ReadFile(d.chainFilePath(username, chainId, category)); err == nil {
		return data, nil
	}
	return os.ReadFile(d.chainFilePath(username, chainId, ""))
}

func (d *RuleStore) chainFilePath(username, chainId, category string) string {
	var paths = []string{d.config.DataDir, constants.DirWorkflows}
	paths = append(paths, username, constants.DirWorkflowsRule)
	if d.isCategoryFolderEnabled() && category != "" {
		paths = append(paths, category)
	}
	paths = append(paths, chainId+constants.RuleChainFileSuffix)
	return path.Join(paths...)
}

// GetAsRuleChain 获取规则链结构体
func (d *RuleStore) GetAsRuleChain(username, chainId string) (types.RuleChain, error) {
	var ruleChain types.RuleChain
	data, err := d.Get(username, chainId)
	if err != nil {
		return ruleChain, err
	}
	if err := json.Unmarshal(data, &ruleChain); err != nil {
		return ruleChain, err
	}
	return ruleChain, nil
}

// List 列出规则链（面向 UI）：关键字搜索、root/disabled 过滤、category 过滤、分页排序。
// 过滤 SystemAgent 链；启动加载请用 AllChains。
// 从索引构造摘要项，不读 DSL 文件（完整 DSL 在打开链时按 id 单独拉取）；
// 每次调用先做磁盘对账，同步绕过 API 的文件变更。
func (d *RuleStore) List(username string, keywords string, root *bool, disabled *bool, category string, size, page int) ([]types.RuleChain, int, error) {
	d.reconcileIfStale()
	var metas []RuleMeta
	for _, meta := range d.getAllIndex() {
		if meta.SystemAgent {
			continue
		}
		if (root == nil || meta.Root == *root) &&
			(disabled == nil || meta.Disabled == *disabled) &&
			categoryMatches(meta.Category, category) {
			if keywords == "" || strings.Contains(meta.Name, keywords) ||
				strings.Contains(meta.ID, keywords) {
				metas = append(metas, meta)
			}
		}
	}

	// 按 updateTime 字符串倒序（最近更新的在前）
	sort.Slice(metas, func(i, j int) bool { return metas[i].UpdateTime > metas[j].UpdateTime })

	totalCount := len(metas)
	if page == 0 {
		size = totalCount
		if size == 0 {
			size = 1
		}
		page = 1
	}
	if size <= 0 {
		size = 20
	}
	if page < 0 {
		page = 0
	}
	start := (page - 1) * size
	if start < 0 {
		start = 0
	}
	end := start + size
	if start > totalCount {
		start = totalCount
	}
	if end > totalCount {
		end = totalCount
	}
	ruleChains := make([]types.RuleChain, 0, end-start)
	for _, meta := range metas[start:end] {
		ruleChains = append(ruleChains, meta.summaryRuleChain())
	}
	return ruleChains, totalCount, nil
}

// summaryRuleChain 由索引元数据构造列表摘要项，不含完整 DSL。
// 字段集对齐消费方：资源树/切换器用 id/name/root/disabled/category/updateTime，
// 管理页用 description/message 和首个 endpoint 类型。
func (m RuleMeta) summaryRuleChain() types.RuleChain {
	addi := make(map[string]interface{}, 4)
	if m.Category != "" {
		addi[constants.KeyCategory] = m.Category
	}
	if m.UpdateTime != "" {
		addi[constants.KeyUpdateTime] = m.UpdateTime
	}
	if m.Description != "" {
		addi[constants.AddiKeyDescription] = m.Description
	}
	if m.Message != "" {
		addi[constants.AddiKeyMessage] = m.Message
	}
	// 实例摘要（键/名称/启停/变量）；链列表接口会补上实时运行状态
	if len(m.Instances) > 0 {
		addi[constants.KeyInstances] = m.Instances
	}
	// 声明过的变量键（不含值）：多实例模板链在列表页的标记
	if len(m.VarKeys) > 0 {
		addi[constants.KeyVarKeys] = m.VarKeys
	}
	summary := types.RuleChain{
		RuleChain: types.RuleChainBaseInfo{
			ID:       m.ID,
			Name:     m.Name,
			Root:     m.Root,
			Disabled: m.Disabled,
		},
	}
	if len(addi) > 0 {
		summary.RuleChain.AdditionalInfo = addi
	}
	if m.FirstEndpointType != "" {
		summary.Metadata.Endpoints = []*types.EndpointDsl{{RuleNode: types.RuleNode{Type: m.FirstEndpointType}}}
	}
	// 摘要只放类型不含配置，与上面 Endpoints 的做法一致；消费方仅据此露出智能体标记/对话入口
	if m.Agent {
		summary.Metadata.Nodes = []*types.RuleNode{{Type: "ai/agent"}}
	}
	return summary
}

// AllChains 读取该用户所有规则链的 ID 和 DSL（含 SystemAgent）。
// 单个文件读取失败跳过。顺序未定义。
func (d *RuleStore) AllChains(username string) (map[string][]byte, error) {
	d.RLock()
	ids := make([]string, 0, len(d.index.Rules))
	for id := range d.index.Rules {
		ids = append(ids, id)
	}
	d.RUnlock()

	result := make(map[string][]byte, len(ids))
	for _, id := range ids {
		def, err := d.Get(username, id)
		if err != nil || len(def) == 0 {
			continue
		}
		result[id] = def
	}
	return result, nil
}

// Delete 删除规则链文件并从索引中移除
func (d *RuleStore) Delete(username, chainId string) error {
	if !constants.IsSafeId(chainId) {
		return errors.New("invalid chain id")
	}
	d.setLastReconcileTime(time.Time{})
	category := d.getCategory(chainId)
	if !isSafeCategory(category) {
		return errors.New("invalid category")
	}
	// 索引分类可能与实际位置不一致（历史遗留），两个候选位置都清理；
	// 只删索引分类路径会漏掉根目录文件，残留文件会被对账复活
	for _, cat := range []string{category, ""} {
		if err := os.RemoveAll(d.chainFilePath(username, chainId, cat)); err != nil {
			return err
		}
	}
	return d.deleteIndex(chainId)
}

func (d *RuleStore) getCategory(chainId string) string {
	d.RLock()
	defer d.RUnlock()
	if meta, ok := d.index.Rules[chainId]; ok {
		return strings.TrimSpace(meta.Category)
	}
	return ""
}

// isSafeCategory 校验 category 不会逃逸出存储根目录，防止路径穿越。
// category 来自客户端可控的 additionalInfo，会被直接拼入存储路径，必须校验。
// 允许 "a/b" 这类多级分类，但禁止 ".." 段和绝对路径。
// categoryMatches 判断规则链的 category 是否落在查询分类之下。
//
// category 是路径式的（如 "collect/modbus"），存储时按 "/" 分段建目录，
// 所以查询父级要能命中子级：query="collect" 命中 "collect/modbus"。
//
// 必须在 "/" 边界上比，不能用裸 strings.HasPrefix ——
// 否则 query="collect" 会误命中兄弟分类 "collection"。
// query 两端的 "/" 先规整掉，避免 "collect/" 与 "collect" 行为不一致。
// "none" 保留作"无分类"筛选，命中 category 为空的链。
func categoryMatches(itemCategory, query string) bool {
	q := strings.Trim(strings.TrimSpace(query), "/")
	if q == "" {
		return true
	}
	c := strings.Trim(itemCategory, "/")
	if q == "none" {
		return strings.TrimSpace(c) == ""
	}
	return c == q || strings.HasPrefix(c, q+"/")
}

func isSafeCategory(category string) bool {
	if category == "" {
		return true
	}
	// Clean 在 Windows 会把分隔符转成 \，必须 Clean 后再 ToSlash 归一，
	// 否则 ../ 前缀检查在 Windows 上失效
	cleaned := filepath.ToSlash(filepath.Clean(category))
	if cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.HasPrefix(cleaned, "/") {
		return false
	}
	return true
}

func (d *RuleStore) saveRuleChain(username, chainId string, def []byte) (string, error) {
	var ruleChain types.RuleChain
	category := ""
	if err := json.Unmarshal(def, &ruleChain); err == nil {
		if cat, ok := ruleChain.RuleChain.GetAdditionalInfo(constants.KeyCategory); ok {
			category = strings.TrimSpace(str.ToString(cat))
		}
	}
	if !isSafeCategory(category) {
		return "", errors.New("invalid category")
	}
	pathStr := d.ruleFilePath(username, chainId, category)
	_ = fs.CreateDirs(pathStr)
	var buf bytes.Buffer
	if err := json.Indent(&buf, def, "", "  "); err != nil {
		return "", err
	}
	filePath := filepath.Join(pathStr, chainId+constants.RuleChainFileSuffix)
	return filePath, file.WriteFileAtomic(filePath, buf.Bytes(), 0o644)
}

// ruleFilePath 规则链 DSL 所在目录（含分类子目录）
func (d *RuleStore) ruleFilePath(username, chainId, category string) string {
	var paths = []string{d.config.DataDir, constants.DirWorkflows}
	paths = append(paths, username, constants.DirWorkflowsRule)
	if d.isCategoryFolderEnabled() && category != "" {
		paths = append(paths, category)
	}
	return path.Join(paths...)
}

// fileModTime 取文件 mtime（UnixNano），取不到返回 0
func fileModTime(filePath string) int64 {
	if info, err := os.Stat(filePath); err == nil {
		return info.ModTime().UnixNano()
	}
	return 0
}

func (d *RuleStore) getIndexPath() string {
	return filepath.Join(d.config.DataDir, constants.DirWorkflows, d.username, constants.DirWorkflowsRule, constants.FileNameIndex)
}

func (d *RuleStore) rebuildIndex() error {
	// 清空重建：版本升级路径复用此方法，不能残留旧条目
	d.Lock()
	d.index.Rules = make(map[string]RuleMeta)
	d.index.SchemaVersion = ruleIndexSchemaVersion
	d.Unlock()
	basePath := d.ruleBasePath()
	d.scanDirectory(basePath, "")
	return d.saveIndex(d.getIndexPath())
}

// ruleBasePath 当前用户规则链 DSL 根目录
func (d *RuleStore) ruleBasePath() string {
	return filepath.Join(d.config.DataDir, constants.DirWorkflows, d.username, constants.DirWorkflowsRule)
}

func (d *RuleStore) scanDirectory(dirPath string, folderCategory string) {
	files, err := os.ReadDir(dirPath)
	if err != nil {
		return
	}
	for _, file := range files {
		if file.IsDir() {
			subCategory := file.Name()
			if folderCategory != "" {
				subCategory = folderCategory + "/" + file.Name()
			}
			d.scanDirectory(filepath.Join(dirPath, file.Name()), subCategory)
			continue
		}
		if filepath.Ext(strings.ToLower(file.Name())) == constants.RuleChainFileSuffix {
			info, err := file.Info()
			if err != nil {
				continue
			}
			d.indexChainFile(filepath.Join(dirPath, file.Name()), folderCategory, info.ModTime().UnixNano())
		}
	}
}

// indexChainFile 读取单个 DSL 文件并写入索引。读取/解析失败静默跳过（与扫描重建同策略）。
func (d *RuleStore) indexChainFile(filePath, folderCategory string, mtime int64) {
	data, err := os.ReadFile(filePath)
	if err != nil {
		return
	}
	var ruleChain types.RuleChain
	if err := json.Unmarshal(data, &ruleChain); err != nil {
		return
	}
	// Backfill empty chain IDs from the file name for indexed legacy DSL files.
	if ruleChain.RuleChain.ID == "" {
		ruleChain.RuleChain.ID = strings.TrimSuffix(filepath.Base(filePath), constants.RuleChainFileSuffix)
	}
	if d.isCategoryFolderEnabled() && folderCategory != "" {
		if ruleChain.RuleChain.AdditionalInfo == nil {
			ruleChain.RuleChain.AdditionalInfo = make(map[string]interface{})
		}
		ruleChain.RuleChain.AdditionalInfo[constants.KeyCategory] = folderCategory
	}
	d.createIndex(ruleChain, mtime)
}

// diskChainFile 磁盘上发现的一个 DSL 文件
type diskChainFile struct {
	id             string
	mtime          int64
	path           string
	folderCategory string
}

// collectDiskChains 递归收集当前用户规则链目录下的 DSL 文件（只列目录不读文件内容）。
// 同 id 多副本（改分类保存未清理旧位置的历史遗留）时只留一份，去留见 resolveDuplicate，
// 其余作为 stale 返回，由对账清除。
func (d *RuleStore) collectDiskChains() (map[string]diskChainFile, []diskChainFile) {
	out := make(map[string]diskChainFile)
	var stale []diskChainFile
	var walk func(dirPath, folderCategory string)
	walk = func(dirPath, folderCategory string) {
		entries, err := os.ReadDir(dirPath)
		if err != nil {
			return
		}
		for _, entry := range entries {
			if entry.IsDir() {
				sub := entry.Name()
				if folderCategory != "" {
					sub = folderCategory + "/" + entry.Name()
				}
				walk(filepath.Join(dirPath, entry.Name()), sub)
				continue
			}
			if filepath.Ext(strings.ToLower(entry.Name())) != constants.RuleChainFileSuffix {
				continue
			}
			info, err := entry.Info()
			if err != nil {
				continue
			}
			id := strings.TrimSuffix(entry.Name(), constants.RuleChainFileSuffix)
			file := diskChainFile{
				id:             id,
				mtime:          info.ModTime().UnixNano(),
				path:           filepath.Join(dirPath, entry.Name()),
				folderCategory: folderCategory,
			}
			if prev, ok := out[id]; ok {
				keep, drop := d.resolveDuplicate(id, prev, file)
				out[id] = keep
				stale = append(stale, drop)
			} else {
				out[id] = file
			}
		}
	}
	walk(d.ruleBasePath(), "")
	return out, stale
}

// mtimeTieWindow 同 id 两个副本的 mtime 差在此之内视为同时写入，不按 mtime 分新旧。
// 落盘文件的 mtime 取自内核的粗粒度时钟（按节拍走，HZ=250 时 4ms 一跳），而手工落盘
// 的文件（scp -p、touch、编辑器保存）带着用户态的高精度时间：同一节拍内刚保存的文件
// mtime 可能比旧副本还小，照 mtime 分会把新文件当旧副本删掉。
// 常见内核配置里最粗的节拍是 10ms（HZ=100），取 5 倍余量。
const mtimeTieWindow = 50 * time.Millisecond

// resolveDuplicate 同 id 的两个副本留一个，返回保留项与待清理项。
// mtime 差超出 mtimeTieWindow 的以 mtime 为准；几乎同时写入时看索引分类——
// 位置与索引分类一致的是 Save 的落点，留它。索引帮不上（无条目、两个副本都不在
// 索引位置）或 mtime 完全相同时，后遍历到的留下，与收敛逻辑引入以来的行为一致。
func (d *RuleStore) resolveDuplicate(id string, a, b diskChainFile) (keep, stale diskChainFile) {
	byMtime := func() (diskChainFile, diskChainFile) {
		if b.mtime >= a.mtime {
			return b, a
		}
		return a, b
	}
	diff := a.mtime - b.mtime
	if diff < 0 {
		diff = -diff
	}
	if diff > int64(mtimeTieWindow) {
		return byMtime()
	}
	d.RLock()
	meta, indexed := d.index.Rules[id]
	d.RUnlock()
	if indexed {
		// 索引里的分类归一成目录名口径：落盘路径是 trim 过的，老索引可能带着首尾空格
		category := strings.TrimSpace(meta.Category)
		aMatch, bMatch := a.folderCategory == category, b.folderCategory == category
		if aMatch != bMatch {
			if aMatch {
				return a, b
			}
			return b, a
		}
	}
	return byMtime()
}

// reconcileIndex 磁盘对账：同步绕过 API 的文件变更——新增（手动上传）、删除、
// 覆写（mtime 变化）、同 id 多副本收敛（以最新为准并清除旧副本）。
// 正常 Save/Delete 已同步索引；无差异时零文件读取。
func (d *RuleStore) reconcileIndex() error {
	disk, stale := d.collectDiskChains()
	d.RLock()
	var toRead []diskChainFile
	var removed []string
	for id, f := range disk {
		cur, ok := d.index.Rules[id]
		if !ok || cur.MTime != f.mtime {
			toRead = append(toRead, f)
		}
	}
	for id := range d.index.Rules {
		if _, ok := disk[id]; !ok {
			removed = append(removed, id)
		}
	}
	d.RUnlock()
	if len(toRead) == 0 && len(removed) == 0 && len(stale) == 0 {
		return nil
	}
	for _, f := range toRead {
		d.indexChainFile(f.path, f.folderCategory, f.mtime)
	}
	if len(removed) > 0 {
		d.Lock()
		for _, id := range removed {
			delete(d.index.Rules, id)
		}
		d.Unlock()
	}
	for _, f := range stale {
		_ = os.Remove(f.path)
	}
	if len(toRead) == 0 && len(removed) == 0 {
		return nil
	}
	return d.saveIndex(d.getIndexPath())
}

func (d *RuleStore) loadIndex(indexPath string) error {
	d.Lock()
	defer d.Unlock()
	file, err := os.Open(indexPath)
	if err != nil {
		return err
	}
	defer file.Close()
	return json.NewDecoder(file).Decode(&d.index)
}

func (d *RuleStore) createIndex(ruleChain types.RuleChain, mtime int64) {
	updateTime, _ := ruleChain.RuleChain.GetAdditionalInfo(constants.KeyUpdateTime)
	category, _ := ruleChain.RuleChain.GetAdditionalInfo(constants.KeyCategory)
	description, _ := ruleChain.RuleChain.GetAdditionalInfo(constants.AddiKeyDescription)
	message, _ := ruleChain.RuleChain.GetAdditionalInfo(constants.AddiKeyMessage)
	var systemAgent bool
	if v, ok := ruleChain.RuleChain.GetAdditionalInfo(constants.KeySystemAgent); ok {
		systemAgent, _ = v.(bool)
	}
	firstEndpointType := ""
	if len(ruleChain.Metadata.Endpoints) > 0 {
		firstEndpointType = ruleChain.Metadata.Endpoints[0].Type
	}
	agent := false
	for _, n := range ruleChain.Metadata.Nodes {
		if n != nil && n.Type == "ai/agent" {
			agent = true
			break
		}
	}
	chainId := ruleChain.RuleChain.ID
	var varKeys []string
	for k := range str.ToStringMapString(ruleChain.RuleChain.Configuration[types.Vars]) {
		varKeys = append(varKeys, k)
	}
	sort.Strings(varKeys)
	meta := RuleMeta{
		Name:              ruleChain.RuleChain.Name,
		ID:                chainId,
		Root:              ruleChain.RuleChain.Root,
		Disabled:          ruleChain.RuleChain.Disabled,
		UpdateTime:        str.ToString(updateTime),
		Category:          strings.TrimSpace(str.ToString(category)),
		Description:       str.ToString(description),
		Message:           str.ToString(message),
		FirstEndpointType: firstEndpointType,
		Agent:             agent,
		MTime:             mtime,
		SystemAgent:       systemAgent,
		Instances:         model.InstanceMetas(model.ParseInstances(&ruleChain)),
		VarKeys:           varKeys,
	}
	d.Lock()
	defer d.Unlock()
	d.index.Rules[chainId] = meta
}

func (d *RuleStore) deleteIndex(chainId string) error {
	d.Lock()
	delete(d.index.Rules, chainId)
	d.Unlock()
	return d.saveIndex(d.getIndexPath())
}

func (d *RuleStore) saveIndex(indexPath string) error {
	d.Lock()
	defer d.Unlock()
	// 先序列化再原子落盘：O_TRUNC 直写在崩溃时会留下半写 index，
	// loadIndex 解析失败曾导致整个用户存储不可用
	var buf bytes.Buffer
	if err := json.NewEncoder(&buf).Encode(d.index); err != nil {
		return err
	}
	return file.WriteFileAtomic(indexPath, buf.Bytes(), 0o644)
}

func (d *RuleStore) reconcileIfStale() {
	if now := time.Now(); now.Sub(d.lastReconcileTime()) > 10*time.Second {
		d.setLastReconcileTime(now)
		_ = d.reconcileIndex()
	}
}

// Stats 直接按索引统计规则链摘要，不构造列表项。口径与 List 默认筛选一致。
func (d *RuleStore) Stats(username string) (store.RuleStats, error) {
	d.reconcileIfStale()
	stats := store.RuleStats{Categories: make(map[string]int)}
	d.RLock()
	defer d.RUnlock()
	for _, meta := range d.index.Rules {
		if meta.SystemAgent {
			continue
		}
		stats.Total++
		if meta.Disabled {
			stats.Disabled++
		}
		if meta.Root {
			stats.Root++
		} else {
			stats.Sub++
		}
		if category := strings.TrimSpace(meta.Category); category != "" {
			stats.Categories[category]++
		}
	}
	return stats, nil
}

func (d *RuleStore) getAllIndex() []RuleMeta {
	d.RLock()
	defer d.RUnlock()
	var items []RuleMeta
	for _, v := range d.index.Rules {
		items = append(items, v)
	}
	return items
}

func (d *RuleStore) isCategoryFolderEnabled() bool {
	if d.config.CategoryFolderEnabled == nil {
		return true
	}
	return *d.config.CategoryFolderEnabled
}
