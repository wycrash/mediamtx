package compatapi

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bluenviron/mediacommon/v2/pkg/formats/fmp4"
	"github.com/bluenviron/mediamtx/internal/conf"
	"github.com/bluenviron/mediamtx/internal/logger"
	"github.com/bluenviron/mediamtx/internal/recorder"
	"github.com/bluenviron/mediamtx/internal/recordstore"
)

const (
	reconcileWalkBatch    = 20
	reconcileWalkPause    = 20 * time.Millisecond
	reconcileInspectPause = 40 * time.Millisecond
	reconcileEdgeWindow   = 24 * time.Hour
	reconcileReadDirBatch = 512
)

var errReconcileStop = errors.New("dvr index reconcile stopped")

// fmp4SegMeta is cached fMP4 playlist metadata so m3u8 generation does not touch disk.
// Tracks are interned on pathIndex and referenced by codecID (1-based).
type fmp4SegMeta struct {
	Duration  time.Duration
	MoofCount uint32
	codecID   uint8
	Ready     bool
	// Size is the media file length when Chunks were computed. A later size
	// mismatch invalidates the stored HLS ranges.
	Size int64
	// Chunks are HLS media slices for files longer than ~15s. Empty means the
	// playlist serves the whole file. Filled by the background chunk worker
	// and persisted in the day pack, not the v1 journal.
	Chunks []hlsMediaChunk
}

// IndexedSegment is a recording segment tracked in memory.
// Rel is relative to common (or an absolute path when common is empty).
type IndexedSegment struct {
	Rel    string
	Start  time.Time
	common string
	fmp4   fmp4SegMeta
	codecs *[][]*fmp4.InitTrack
	// countedInMeta is true once this Ready segment is reflected in day
	// counters and diskRanges. Index/meta are updated incrementally; writeMeta
	// only persists those caches and must not rescan pe.segments.
	countedInMeta bool
}

// Name is the segment basename used in playlists and byName lookups.
func (s *IndexedSegment) Name() string {
	if s == nil || s.Rel == "" {
		return ""
	}
	return filepath.Base(s.Rel)
}

// Fpath is the absolute file path reconstructed from the interned common prefix.
func (s *IndexedSegment) Fpath() string {
	if s == nil {
		return ""
	}
	if s.common == "" || filepath.IsAbs(filepath.FromSlash(s.Rel)) {
		return filepath.FromSlash(s.Rel)
	}
	return dvrAbsPath(s.common, s.Rel)
}

func (s *IndexedSegment) tracks() []*fmp4.InitTrack {
	if s == nil || s.codecs == nil {
		return nil
	}
	return codecTracks(*s.codecs, s.fmp4.codecID)
}

func codecTracks(codecs [][]*fmp4.InitTrack, id uint8) []*fmp4.InitTrack {
	if id == 0 || int(id) > len(codecs) {
		return nil
	}
	return codecs[id-1]
}

// segmentRelFast derives a relative path without filepath.Abs syscalls.
func segmentRelFast(common, fpath string) string {
	if fpath == "" {
		return ""
	}
	if common == "" {
		return filepath.ToSlash(fpath)
	}
	rest, ok := strings.CutPrefix(fpath, common)
	if !ok {
		return dvrRelPath(common, fpath)
	}
	rest = strings.TrimLeft(rest, `/\`)
	if rest == "" {
		return filepath.ToSlash(filepath.Base(fpath))
	}
	return filepath.ToSlash(rest)
}

func bindSeg(pe *pathIndex, fpath string, start time.Time) *IndexedSegment {
	common := ""
	var codecs *[][]*fmp4.InitTrack
	if pe != nil {
		common = pe.commonFor(fpath)
		codecs = &pe.internedTracks
	}
	return &IndexedSegment{
		Rel:    segmentRelFast(common, fpath),
		Start:  start,
		common: common,
		codecs: codecs,
	}
}

type pathIndex struct {
	segments        []*IndexedSegment
	byName          map[string]*IndexedSegment
	ranges          []RecordingRange
	rangesOK        bool
	segmentDuration time.Duration
	internedTracks  [][]*fmp4.InitTrack
	persist         *dvrPersist
	commonPath      string
	layout          dvrPathLayout
	layouts         []dvrPathLayout
	days            []dvrDayInfo
	diskDays        map[string]map[string]int // common → day → nseg
	diskRanges      map[string][]RecordingRange
	openDay         string
	pinnedDays      map[string]struct{}
	// repairDays are (disk,day) pairs whose journal/snap failed to load.
	// Reconcile rebuilds only these days — not the whole path.
	repairDays []repairDay
	// complete is true after a trusted meta load or a finished directory
	// rebuild. Live OnSegmentComplete inserts must not set this: otherwise a
	// path that is still missing its on-disk index looks non-empty and only
	// the new edge is indexed while other cameras are still rebuilding.
	complete bool
	// checkedDisk is true after loadPath has looked for this path's meta.
	// Live recording creates a pathIndex with complete=false before that;
	// those must not appear in the rebuild queue or the UI lists every
	// camera that started streaming during startup.
	checkedDisk bool
	// reinspectNext is set when the path is re-enabled. The next completed
	// fMP4 file is inspected once so a new stream init is interned; later
	// segments keep the existing skip-inspect hot path.
	reinspectNext bool
}

// repairDay identifies a per-disk day index that must be rebuilt from media files.
type repairDay struct {
	common string
	day    string
}

func (pe *pathIndex) setLayouts(layouts []dvrPathLayout) {
	if pe == nil {
		return
	}
	pe.layouts = layouts
	if len(layouts) > 0 {
		pe.layout = layouts[0]
		pe.commonPath = layouts[0].common
	}
}

func (pe *pathIndex) allLayouts() []dvrPathLayout {
	if pe == nil {
		return nil
	}
	if len(pe.layouts) > 0 {
		return pe.layouts
	}
	if pe.layout.common != "" || pe.layout.meta != "" {
		return []dvrPathLayout{pe.layout}
	}
	return nil
}

func (pe *pathIndex) commonFor(fpath string) string {
	if pe == nil {
		return ""
	}
	if l := layoutForFpath(pe.allLayouts(), fpath); l.common != "" {
		return l.common
	}
	return pe.commonPath
}

func (pe *pathIndex) selectLayoutForFpath(fpath string) {
	if pe == nil {
		return
	}
	if l := layoutForFpath(pe.allLayouts(), fpath); l.common != "" {
		pe.layout = l
	}
}

func (pe *pathIndex) setDiskDayNSeg(common, day string, n int) {
	if pe == nil || common == "" || day == "" {
		return
	}
	if n < 0 {
		n = 0
	}
	if n == 0 {
		if pe.diskDays != nil && pe.diskDays[common] != nil {
			delete(pe.diskDays[common], day)
		}
		return
	}
	if pe.diskDays == nil {
		pe.diskDays = make(map[string]map[string]int)
	}
	if pe.diskDays[common] == nil {
		pe.diskDays[common] = make(map[string]int)
	}
	pe.diskDays[common][day] = n
}

func (pe *pathIndex) dayNSeg(day string) int {
	if pe == nil || day == "" {
		return 0
	}
	for _, d := range pe.days {
		if d.Date == day {
			return int(d.NSeg)
		}
	}
	return 0
}

func (pe *pathIndex) diskDayNSeg(common, day string) int {
	if pe == nil || common == "" || day == "" || pe.diskDays == nil {
		return 0
	}
	return pe.diskDays[common][day]
}

func (pe *pathIndex) loadDiskDays(common string, days []dvrDayInfo) {
	for _, d := range days {
		pe.setDiskDayNSeg(common, d.Date, int(d.NSeg))
	}
}

func (pe *pathIndex) storeDiskRanges(common string, ranges []RecordingRange) {
	if pe == nil || common == "" {
		return
	}
	if pe.diskRanges == nil {
		pe.diskRanges = make(map[string][]RecordingRange)
	}
	pe.diskRanges[common] = append([]RecordingRange(nil), ranges...)
}

func (pe *pathIndex) appendDiskRange(common string, start time.Time, dur time.Duration) {
	if pe == nil || common == "" {
		pe.appendSegRange(start, dur)
		return
	}
	if pe.diskRanges == nil {
		pe.diskRanges = make(map[string][]RecordingRange)
	}
	pe.diskRanges[common] = appendRecordingRange(pe.diskRanges[common], start, dur, pe.segmentDuration)
	pe.appendSegRange(start, dur)
}

func (idx *Index) fillLayoutsLocked(pe *pathIndex, pathName string) {
	if pe == nil || len(pe.layouts) > 0 || idx.pathConfs == nil {
		return
	}
	pathConf, _, err := conf.FindPathConf(idx.pathConfs, pathName)
	if err != nil || pathConf == nil {
		return
	}
	pe.setLayouts(makeDvrLayouts(pathConf, pathName))
}

// IndexLoadStats is returned by Index.LoadFromDisk.
type IndexLoadStats struct {
	Paths     int
	Segments  int
	DiskPaths int
	Inspected int
	Removed   int
	Added     int
	Built     int
}

// Index keeps an in-memory inventory of recording segments.
type Index struct {
	mutex     sync.RWMutex
	paths     map[string]*pathIndex
	pathConfs map[string]*conf.Path
	persistOK bool
	dayCache  map[dayCacheKey]*loadedDay
	dayLRU    []dayCacheKey

	progressMu   sync.RWMutex
	progressPath string

	// snapMemo caches parsed day journals for the duration of loadPath so the
	// same file is not ReadFile'd and replayed for healthy-check, repair, and pin.
	snapMemoMu sync.Mutex
	snapMemo   map[string]snapMemoEntry

	// debug tracks hot-path CPU/disk work (segment churn, writeMeta, reconcile).
	debug indexDebugStats
	// Parent receives slow-op Info logs when set by Server.
	Parent logger.Writer

	chunkQ    chan chunkJob
	chunkMu   sync.Mutex
	chunkPath string
	chunkSeg  int
	chunkIdle bool
	chunkGen  uint64
	packDirty map[packDirtyKey]struct{}

	// indexEngine selects RAM policy. Empty / hybrid pins only the last
	// indexEngineHybridDay days. inram pins every day journal.
	indexEngine          conf.IndexEngine
	indexEngineHybridDay int

	dirListMu    sync.Mutex
	dirListCache map[string][]cachedDirEnt
	metaDirty    map[string]int
}

type snapMemoEntry struct {
	snap    dvrSnapshot
	ops     []dvrJournalOp
	ok      bool
	corrupt bool
}

// NewIndex allocates an Index.
func NewIndex() *Index {
	return &Index{
		paths:     make(map[string]*pathIndex),
		dayCache:  make(map[dayCacheKey]*loadedDay),
		chunkQ:    make(chan chunkJob, 1024),
		packDirty: make(map[packDirtyKey]struct{}),
	}
}

// ConfigureEngine selects the RAM policy for day journals. hybrid (default)
// pins the last hybridDay days and loads the rest on demand. inram pins every
// day. When hybridDay is at least the archive depth, hybrid matches inram.
func (idx *Index) ConfigureEngine(engine conf.IndexEngine, hybridDay int) {
	if idx == nil {
		return
	}
	idx.mutex.Lock()
	defer idx.mutex.Unlock()
	idx.indexEngine = engine
	idx.indexEngineHybridDay = hybridDay
}

func (idx *Index) engineIsHybrid() bool {
	return idx != nil && idx.indexEngine == conf.IndexEngineHybrid
}

// recentDayLimit is how many newest day journals stay pinned. 0 means all days
// (inram engine, or hybrid engine when the caller should treat the archive as fully hot).
func (idx *Index) recentDayLimit() int {
	if !idx.engineIsHybrid() {
		return 0
	}
	n := idx.indexEngineHybridDay
	if n < 1 {
		return 1
	}
	return n
}

func recentDays(days []dvrDayInfo, limit int) []dvrDayInfo {
	if limit <= 0 || len(days) <= limit {
		return days
	}
	return days[len(days)-limit:]
}

func (idx *Index) logInfo(format string, args ...any) {
	if idx == nil || idx.Parent == nil {
		return
	}
	idx.Parent.Log(logger.Info, format, args...)
}

func (idx *Index) logIndexIO(op, path string, n int64, d time.Duration, err error) {
	if idx == nil || idx.Parent == nil {
		return
	}
	status := "ok"
	if err != nil {
		if os.IsNotExist(err) {
			status = "missing"
		} else {
			status = err.Error()
		}
	}
	idx.logInfo("index io op=%s file=%s bytes=%s in %s status=%s",
		op, path, formatLoadBytes(n), d, status)
}

func (idx *Index) readIndexFile(op, path string) ([]byte, error) {
	t := time.Now()
	data, err := os.ReadFile(path)
	n := int64(0)
	if err == nil {
		n = int64(len(data))
	}
	idx.logIndexIO(op, path, n, time.Since(t), err)
	return data, err
}

func (idx *Index) statIndexFile(op, path string) error {
	t := time.Now()
	fi, err := os.Stat(path)
	n := int64(0)
	if err == nil {
		n = fi.Size()
	}
	idx.logIndexIO(op, path, n, time.Since(t), err)
	return err
}

func (idx *Index) logSlow(op, pathName string, d time.Duration, detail string) {
	if idx == nil || idx.Parent == nil || d < slowOpLogThreshold {
		return
	}
	if detail == "" {
		idx.Parent.Log(logger.Info, "slow %s path=%s took %s", op, pathName, d)
		return
	}
	idx.Parent.Log(logger.Info, "slow %s path=%s took %s (%s)", op, pathName, d, detail)
}

// DebugSnapshot returns cumulative hot-path counters since the last ResetDebugInterval.
func (idx *Index) DebugSnapshot() debugStatsSnapshot {
	if idx == nil {
		return debugStatsSnapshot{}
	}
	return idx.debug.snapshot()
}

// ResetDebugInterval returns the interval snapshot and zeroes interval counters.
func (idx *Index) ResetDebugInterval() debugStatsSnapshot {
	if idx == nil {
		return debugStatsSnapshot{}
	}
	return idx.debug.resetInterval()
}

// PendingDayRepairCount returns how many path/day journals still need repair.
// Disabled paths are excluded: their repairs wait until the path is enabled.
func (idx *Index) PendingDayRepairCount() int {
	idx.mutex.RLock()
	defer idx.mutex.RUnlock()
	n := 0
	for name, pe := range idx.paths {
		if pe == nil || !idx.pathConfEnabledLocked(name) {
			continue
		}
		n += len(pe.repairDays)
	}
	return n
}

// EnablePersist installs path config so live OnSegmentCreate/Complete can
// decode files and append journals before LoadFromDisk finishes.
func (idx *Index) EnablePersist(pathConfs map[string]*conf.Path) {
	idx.mutex.Lock()
	idx.pathConfs = pathConfs
	idx.persistOK = true
	idx.mutex.Unlock()
}

// ReloadPathConfs updates path configuration used for decoding / durations.
// Unchanged cameras keep RAM, journals, and persist.hash. Identity changes
// (recordPath / format / storage) queue a rebuild of that path only. Paths
// that were not previously indexed load their on-disk snapshot+journal, the
// same way LoadFromDisk does at startup.
func (idx *Index) ReloadPathConfs(pathConfs map[string]*conf.Path) IndexLoadStats {
	return idx.loadNewPaths(idx.stagePathConfs(pathConfs))
}

// stagePathConfs applies in-memory path configuration and returns recording
// paths that were not indexed yet. Disk load of those paths is loadNewPaths.
func (idx *Index) stagePathConfs(pathConfs map[string]*conf.Path) []string {
	idx.mutex.Lock()
	oldConfs := idx.pathConfs
	idx.pathConfs = pathConfs
	known := make(map[string]struct{}, len(idx.paths))
	identityChanged := make([]string, 0)
	for name, pe := range idx.paths {
		known[name] = struct{}{}
		newConf, _, err := conf.FindPathConf(pathConfs, name)
		if err != nil || newConf == nil {
			continue
		}
		dur := time.Duration(newConf.RecordSegmentDuration)
		if pe.segmentDuration != dur {
			pe.segmentDuration = dur
			pe.rangesOK = false
		}
		if pathIdentityChanged(pe, oldConfs, newConf, name) {
			identityChanged = append(identityChanged, name)
		}
	}
	idx.mutex.Unlock()

	for _, name := range identityChanged {
		idx.OnPathDisabled(name)
		idx.MarkNeedsRebuild(name)
		idx.logInfo("recording index identity changed path=%s queued rebuild", name)
	}

	newNames := make([]string, 0)
	for _, pathName := range recordingPathNames(pathConfs) {
		if _, ok := known[pathName]; ok {
			continue
		}
		newNames = append(newNames, pathName)
	}
	return newNames
}

// loadNewPaths reads the on-disk snapshot for paths staged by stagePathConfs.
// A path removed from the configuration before its turn is skipped.
func (idx *Index) loadNewPaths(names []string) IndexLoadStats {
	var st IndexLoadStats
	if idx == nil || len(names) == 0 {
		return st
	}
	before := idx.SegmentCount()
	seen := make(map[string]struct{}, len(names))
	unique := make([]string, 0, len(names))
	for _, pathName := range names {
		if _, ok := seen[pathName]; ok {
			continue
		}
		seen[pathName] = struct{}{}
		unique = append(unique, pathName)
	}
	for i, pathName := range unique {
		idx.mutex.RLock()
		pe := idx.paths[pathName]
		if pe != nil && pe.checkedDisk {
			idx.mutex.RUnlock()
			continue
		}
		pathConfs := idx.pathConfs
		idx.mutex.RUnlock()
		pathConf, _, err := conf.FindPathConf(pathConfs, pathName)
		if err != nil || pathConf == nil {
			continue
		}
		st.Paths++
		idx.logInfo("loading recording index path=%s (%d/%d)", pathName, i+1, len(unique))
		tPath := time.Now()
		ps := idx.loadPath(pathConf, pathName, nil)
		if ps.fromDisk {
			st.DiskPaths++
		}
		idx.logInfo("loaded recording index path=%s (%d/%d) fromDisk=%v segments=%d in %s",
			pathName, i+1, len(unique), ps.fromDisk, ps.segments, time.Since(tPath))
	}
	st.Segments = idx.SegmentCount() - before
	return st
}

func pathIdentityChanged(pe *pathIndex, oldConfs map[string]*conf.Path, newConf *conf.Path, name string) bool {
	if newConf == nil {
		return false
	}
	newHash := dvrIndexHash(newConf, name)
	if pe != nil && pe.persist != nil && pe.persist.hash != 0 {
		return pe.persist.hash != newHash
	}
	if oldConfs == nil {
		return false
	}
	oldConf, _, err := conf.FindPathConf(oldConfs, name)
	if err != nil || oldConf == nil {
		return false
	}
	return dvrIndexHash(oldConf, name) != newHash
}

// OnPathDisabled closes the live day journal without rewriting packs or
// walking recordings. Call after the recorder has flushed its last segment.
func (idx *Index) OnPathDisabled(pathName string) {
	if idx == nil || pathName == "" {
		return
	}
	idx.mutex.Lock()
	pe := idx.paths[pathName]
	if pe == nil || pe.persist == nil {
		idx.mutex.Unlock()
		return
	}
	p := pe.persist
	idx.mutex.Unlock()
	p.closeJournal()
	idx.mutex.Lock()
	if pe := idx.paths[pathName]; pe != nil && pe.persist == p {
		p.ready = false
	}
	idx.mutex.Unlock()
}

// OnPathEnabled prepares a re-enabled path so the next completed file is
// inspected once. If today's pinned RAM is missing journal segments, pinDay
// merges them. Startup load is not involved.
func (idx *Index) OnPathEnabled(pathName string) {
	if idx == nil || pathName == "" {
		return
	}
	idx.mutex.Lock()
	pe := idx.paths[pathName]
	if pe == nil {
		idx.mutex.Unlock()
		return
	}
	pe.reinspectNext = true
	day := pe.openDay
	if day == "" {
		day = dvrDayDate(time.Now())
	}
	needPin := false
	if day != "" && pe.dayIsPinned(day) {
		nRAM := 0
		for _, s := range pe.segments {
			if dvrDayDate(s.Start) == day {
				nRAM++
			}
		}
		if n := pe.dayNSeg(day); n > 0 && nRAM < n {
			needPin = true
		}
	}
	idx.mutex.Unlock()
	if needPin {
		idx.pinDay(pathName, day)
	}
}

// LoadFromDisk loads snapshot+journal if present. It never walks recordings:
// the HTTP API can start immediately. A missing or broken index is rebuilt
// immediately by ReconcileAll without I/O throttling.
// Live segments already in RAM (OnSegmentCreate during startup) are kept.
func (idx *Index) LoadFromDisk(pathConfs map[string]*conf.Path) IndexLoadStats {
	return idx.loadFromDisk(pathConfs, nil)
}

func (idx *Index) loadFromDisk(pathConfs map[string]*conf.Path, stop <-chan struct{}) IndexLoadStats {
	var st IndexLoadStats
	idx.mutex.Lock()
	idx.pathConfs = pathConfs
	idx.persistOK = true
	idx.mutex.Unlock()

	tScan := time.Now()
	pathNames := recordingPathNames(pathConfs)
	idx.logInfo("scanning recording paths found %d in %s", len(pathNames), time.Since(tScan))
	st.Paths = len(pathNames)
	for i, pathName := range pathNames {
		if stopped(stop) {
			break
		}
		pathConf, _, err := conf.FindPathConf(pathConfs, pathName)
		if err != nil {
			continue
		}
		idx.logInfo("loading recording index path=%s (%d/%d)", pathName, i+1, len(pathNames))
		idx.setProgressPath(pathName)
		tPath := time.Now()
		var tr *loadPathOps
		if i < loadPathDetailN {
			tr = &loadPathOps{}
		}
		ps := idx.loadPath(pathConf, pathName, tr)
		if ps.fromDisk {
			st.DiskPaths++
		}
		idx.logInfo("loaded recording index path=%s (%d/%d) fromDisk=%v segments=%d days=%d present=%d missing=%d pin=%d layouts=%d in %s",
			pathName, i+1, len(pathNames), ps.fromDisk, ps.segments, ps.days, ps.present, ps.missing, ps.pinned, ps.layouts, time.Since(tPath))
		idx.logLoadPathOps(pathName, tr)
	}
	idx.setProgressPath("")
	st.Segments = idx.SegmentCount()
	return st
}

func recordingPathNames(pathConfs map[string]*conf.Path) []string {
	names := make(map[string]struct{})
	for _, pathConf := range pathConfs {
		if pathConf == nil {
			continue
		}
		if pathConf.Regexp == nil {
			if pathConf.Name != "" {
				names[pathConf.Name] = struct{}{}
			}
			continue
		}
		for name := range regexpPathNamesFromDirs(pathConf) {
			names[name] = struct{}{}
		}
	}
	out := make([]string, 0, len(names))
	for name := range names {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

func regexpPathNamesFromDirs(pathConf *conf.Path) map[string]struct{} {
	ret := make(map[string]struct{})
	hasPathVar := strings.Contains(pathConf.RecordPath, "%path")
	for _, raw := range pathConf.RecordPathFormats() {
		recordPath := recordstore.PathAddExtension(raw, pathConf.RecordFormat)
		recordPath, _ = filepath.Abs(recordPath)
		common := recordstore.CommonPath(recordPath)
		if common == "" {
			continue
		}
		entries, err := os.ReadDir(common)
		if err != nil {
			continue
		}
		for _, e := range entries {
			name := e.Name()
			if strings.HasPrefix(name, dvrSnapName) || strings.HasPrefix(name, dvrMetaName) {
				continue
			}
			if isDayDirName(name) {
				continue
			}
			if hasPathVar && e.IsDir() {
				if err := conf.IsValidPathName(name); err != nil {
					continue
				}
				if pathConf.Regexp != nil && pathConf.Regexp.MatchString(name) {
					ret[name] = struct{}{}
				}
			}
		}
	}
	return ret
}

type pathLoadStats struct {
	fromDisk bool
	segments int
	days     int
	present  int
	missing  int
	pinned   int
	layouts  int
}

const loadPathDetailN = 2

type loadDayOp struct {
	day      string
	d        time.Duration
	read     time.Duration
	parse    time.Duration
	segs     int
	ops      int
	snapB    int64
	journalB int64
	ok       bool
	corrupt  bool
}

type loadPathOps struct {
	layouts time.Duration
	meta    time.Duration
	days    time.Duration
	pin     time.Duration
	bind    time.Duration
	ranges  time.Duration
	merge   time.Duration
	pinN    int
	rebuild bool
	dayOps  []loadDayOp
}

func (op *loadPathOps) summary() string {
	if op == nil {
		return ""
	}
	okN := 0
	for _, d := range op.dayOps {
		if d.ok {
			okN++
		}
	}
	ranges := op.ranges.String()
	if op.rebuild {
		ranges = "rebuild " + ranges
	}
	return fmt.Sprintf("layouts=%s meta=%s days=%s (n=%d ok=%d) pin=%s (n=%d) bind=%s ranges=%s merge=%s",
		op.layouts, op.meta, op.days, len(op.dayOps), okN, op.pin, op.pinN, op.bind, ranges, op.merge)
}

func (op *loadPathOps) daysLine() string {
	if op == nil || len(op.dayOps) == 0 {
		return ""
	}
	days := append([]loadDayOp(nil), op.dayOps...)
	sort.Slice(days, func(i, j int) bool { return days[i].d > days[j].d })
	limit := len(days)
	prefix := ""
	if limit > 6 {
		limit = 3
		prefix = "slowest "
	}
	parts := make([]string, 0, limit)
	for _, d := range days[:limit] {
		st := "ok"
		if d.corrupt {
			st = "corrupt"
		} else if !d.ok {
			st = "skip"
		}
		parts = append(parts, fmt.Sprintf("%s %s read=%s parse=%s segs=%d ops=%d snap=%s journal=%s %s",
			d.day, d.d, d.read, d.parse, d.segs, d.ops, formatLoadBytes(d.snapB), formatLoadBytes(d.journalB), st))
	}
	s := prefix + strings.Join(parts, "; ")
	if len(days) > limit {
		s += fmt.Sprintf(" (%d more)", len(days)-limit)
	}
	return s
}

func formatLoadBytes(n int64) string {
	if n <= 0 {
		return "0B"
	}
	if n < 1024 {
		return fmt.Sprintf("%dB", n)
	}
	if n < 1024*1024 {
		return fmt.Sprintf("%.1fKB", float64(n)/1024)
	}
	return fmt.Sprintf("%.1fMB", float64(n)/(1024*1024))
}

func (idx *Index) logLoadPathOps(pathName string, tr *loadPathOps) {
	if tr == nil {
		return
	}
	idx.logInfo("recording index path=%s load ops %s", pathName, tr.summary())
	if line := tr.daysLine(); line != "" {
		idx.logInfo("recording index path=%s load days %s", pathName, line)
	}
}

func (idx *Index) loadPath(pathConf *conf.Path, pathName string, tr *loadPathOps) pathLoadStats {
	idx.beginSnapMemo()
	defer idx.endSnapMemo()

	var st pathLoadStats
	tLayouts := time.Now()
	layouts := makeDvrLayouts(pathConf, pathName)
	if tr != nil {
		tr.layouts = time.Since(tLayouts)
	}
	st.layouts = len(layouts)

	p := newDvrPersist(pathConf, pathName)
	nominal := time.Duration(pathConf.RecordSegmentDuration)
	today := dvrDayDate(time.Now())

	var mergedRanges []RecordingRange
	var mergedDays []dvrDayInfo
	var repairs []repairDay
	trusted := 0

	for _, l := range layouts {
		meta, diskRepairs, loadedDays, ok := idx.loadDiskMeta(l, p.hash, tr)
		if !ok {
			continue
		}
		trusted++
		repairs = append(repairs, diskRepairs...)
		mergedRanges = mergeRecordingRanges(mergedRanges, meta.Ranges, nominal)
		mergedDays = mergeDayInfosSum(mergedDays, loadedDays)
		idx.mutex.Lock()
		pe := idx.ensurePathLocked(pathName)
		pe.loadDiskDays(l.common, loadedDays)
		pe.storeDiskRanges(l.common, meta.Ranges)
		idx.mutex.Unlock()
		st.present += len(loadedDays)
		st.missing += len(diskRepairs)
	}

	idx.mutex.Lock()
	pe := idx.ensurePathLocked(pathName)
	pe.setLayouts(layouts)
	if pe.persist == nil {
		pe.persist = p
	}
	idx.mutex.Unlock()

	if trusted == 0 {
		idx.mutex.Lock()
		if pe := idx.paths[pathName]; pe != nil {
			pe.checkedDisk = true
		}
		idx.mutex.Unlock()
		tMerge := time.Now()
		idx.mergeLiveAfterLoad(pathName)
		if tr != nil {
			tr.merge = time.Since(tMerge)
		}
		return st
	}

	rangesOK := len(mergedRanges) > 0 || len(mergedDays) == 0
	idx.mutex.Lock()
	pe = idx.ensurePathLocked(pathName)
	pe.setLayouts(layouts)
	if pe.persist == nil {
		pe.persist = p
	}
	pe.ranges = mergedRanges
	pe.rangesOK = rangesOK
	pe.days = mergedDays
	pe.repairDays = repairs
	pe.complete = trusted == len(layouts)
	pe.checkedDisk = true
	livePinned := pe.pinnedDays
	liveOpen := pe.openDay
	pe.pinnedDays = make(map[string]struct{})
	for d := range livePinned {
		pe.pinnedDays[d] = struct{}{}
	}
	if liveOpen != "" {
		pe.openDay = liveOpen
	}
	idx.mutex.Unlock()

	st.days = len(mergedDays)
	if tr != nil {
		tr.pin = 0
		tr.pinN = 0
	}
	tBind := time.Now()
	for _, d := range mergedDays {
		if d.Date != today {
			continue
		}
		idx.mutex.RLock()
		alreadyBound := false
		if pe := idx.paths[pathName]; pe != nil && pe.persist != nil && pe.persist.ready && pe.openDay == today {
			alreadyBound = true
		}
		idx.mutex.RUnlock()
		if !alreadyBound {
			idx.bindPersist(pathName, today)
		}
		journalOps := 0
		for _, l := range layouts {
			if ops, ok := idx.cachedJournalOps(l, today); ok {
				journalOps += len(ops)
			}
		}
		idx.mutex.Lock()
		if pe := idx.paths[pathName]; pe != nil && pe.persist != nil && pe.persist.journal == nil {
			pe.persist.journalOps = journalOps
		}
		idx.mutex.Unlock()
		break
	}
	if tr != nil {
		tr.bind = time.Since(tBind)
	}
	tRanges := time.Now()
	if !rangesOK || !rangesCoverDays(mergedRanges, mergedDays) {
		idx.logInfo("index io op=rebuild-ranges-on-load path=%s ranges=%d days=%d cover=%v",
			pathName, len(mergedRanges), len(mergedDays), rangesCoverDays(mergedRanges, mergedDays))
		idx.rebuildRangesFromDayFiles(pathName, false)
		if tr != nil {
			tr.rebuild = true
		}
	}
	if tr != nil {
		tr.ranges = time.Since(tRanges)
	}
	tMerge := time.Now()
	idx.mergeLiveAfterLoad(pathName)
	if tr != nil {
		tr.merge = time.Since(tMerge)
	}
	st.fromDisk = trusted == len(layouts)
	st.segments = idx.pathSegmentCount(pathName)
	return st
}

// mergeLiveAfterLoad re-applies in-RAM live segments onto ranges/day counts
// after a disk load overwrote them from meta.
func (idx *Index) mergeLiveAfterLoad(pathName string) {
	idx.mutex.Lock()
	defer idx.mutex.Unlock()
	pe := idx.paths[pathName]
	if pe == nil || len(pe.segments) == 0 {
		return
	}
	dayN := make(map[string]int)
	for _, s := range pe.segments {
		if s == nil {
			continue
		}
		dur := s.fmp4.Duration
		if dur <= 0 {
			dur = pe.segmentDuration
		}
		if dur > 0 {
			pe.appendSegRange(s.Start, dur)
		}
		dayN[dvrDayDate(s.Start)]++
	}
	for day, n := range dayN {
		if n > pe.dayNSeg(day) {
			pe.setDayNSeg(day, n)
		}
	}
}

// ReconcileAll repairs the index without re-reading known files.
// Incomplete paths (missing/corrupt meta) get a full directory rebuild.
// Paths with trusted meta but damaged day journals rebuild only those days.
func (idx *Index) ReconcileAll(stop <-chan struct{}, slow bool) IndexLoadStats {
	var st IndexLoadStats
	if stopped(stop) {
		return st
	}
	idx.mutex.RLock()
	pathConfs := idx.pathConfs
	idx.mutex.RUnlock()
	if pathConfs == nil {
		return st
	}

	tScan := time.Now()
	pathNames := recordingPathNames(pathConfs)
	if !slow {
		idx.logInfo("recording index scanning paths found %d in %s", len(pathNames), time.Since(tScan))
	}
	return idx.reconcilePathList(pathNames, pathConfs, stop, slow, true)
}

// ReconcileQueued rebuilds incomplete paths and repairs damaged day journals.
// Healthy neighbors are not edge-scanned.
func (idx *Index) ReconcileQueued(stop <-chan struct{}) IndexLoadStats {
	var st IndexLoadStats
	if stopped(stop) {
		return st
	}
	idx.mutex.RLock()
	pathConfs := idx.pathConfs
	idx.mutex.RUnlock()
	if pathConfs == nil {
		return st
	}
	pathNames := idx.queuedReconcilePaths()
	if len(pathNames) == 0 {
		return st
	}
	idx.logInfo("recording index queued reconcile paths=%d", len(pathNames))
	return idx.reconcilePathList(pathNames, pathConfs, stop, false, false)
}

func (idx *Index) queuedReconcilePaths() []string {
	idx.mutex.RLock()
	defer idx.mutex.RUnlock()
	out := make([]string, 0)
	for name, pe := range idx.paths {
		if pe == nil || !idx.pathConfEnabledLocked(name) {
			continue
		}
		if (pe.checkedDisk && !pe.complete) || len(pe.repairDays) > 0 {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}

func (idx *Index) reconcilePathList(
	pathNames []string,
	pathConfs map[string]*conf.Path,
	stop <-chan struct{},
	slow bool,
	edges bool,
) IndexLoadStats {
	var st IndexLoadStats
	st.Paths = len(pathNames)
	nPaths := len(pathNames)
	for i, pathName := range pathNames {
		if stopped(stop) {
			break
		}
		idx.setProgressPath(pathName)
		pathConf, _, err := conf.FindPathConf(pathConfs, pathName)
		if err != nil {
			continue
		}
		if !slow {
			idx.logInfo("recording index updating path=%s (%d/%d)", pathName, i+1, nPaths)
		}
		tPath := time.Now()
		mode, ins, add, del, built := idx.reconcileOnePath(pathName, pathConf, stop, slow, edges)
		pathDur := time.Since(tPath)
		idx.debug.noteReconcilePath(pathDur)
		if !slow {
			idx.logInfo("recording index updated path=%s (%d/%d) mode=%s ins=%d add=%d del=%d in %s",
				pathName, i+1, nPaths, mode, ins, add, del, pathDur)
		} else {
			idx.logSlow("reconcilePath", pathName, pathDur,
				fmt.Sprintf("mode=%s ins=%d add=%d del=%d", mode, ins, add, del))
		}
		st.Built += built
		st.Inspected += ins
		st.Added += add
		st.Removed += del
	}
	idx.setProgressPath("")
	st.Segments = idx.SegmentCount()
	st.DiskPaths = st.Paths
	return st
}

func (idx *Index) reconcileOnePath(
	pathName string,
	pathConf *conf.Path,
	stop <-chan struct{},
	slow bool,
	edges bool,
) (mode string, ins, add, del, built int) {
	// Disabled paths keep loaded meta for archive, but must not burn CPU on
	// full directory rebuild / day repair / edge scan until re-enabled.
	if pathConf != nil && !pathConf.Enabled {
		return "skip-disabled", 0, 0, 0, 0
	}
	if idx.pathNeedsRebuild(pathName) {
		ins, add, del = idx.buildPathFromDir(pathName, pathConf, stop, slow)
		if add > 0 {
			built = 1
		}
		return "rebuild", ins, add, del, built
	}
	mode = "skip"
	if repairs := idx.takeRepairDays(pathName); len(repairs) > 0 {
		mode = "repairDays"
		ins, add, del = idx.rebuildRepairDays(pathName, pathConf, repairs, stop, slow)
		if add > 0 {
			built = 1
		}
	}
	if !edges {
		return mode, ins, add, del, built
	}
	if !slow && idx.rangesNeedRepair(pathName) {
		mode = "ranges+edges"
		idx.rebuildRangesFromDayFiles(pathName, true)
	} else if mode == "skip" {
		mode = "edges"
	}
	i2, a2, d2 := idx.reconcilePathEdges(pathName, pathConf, stop, slow)
	ins += i2
	add += a2
	del += d2
	return mode, ins, add, del, built
}

func (idx *Index) takeRepairDays(pathName string) []repairDay {
	idx.mutex.Lock()
	defer idx.mutex.Unlock()
	pe := idx.paths[pathName]
	if pe == nil || len(pe.repairDays) == 0 {
		return nil
	}
	out := pe.repairDays
	pe.repairDays = nil
	return out
}

// HasPendingDayRepairs reports whether any enabled path still has damaged day indexes.
func (idx *Index) HasPendingDayRepairs() bool {
	idx.mutex.RLock()
	defer idx.mutex.RUnlock()
	for name, pe := range idx.paths {
		if pe != nil && len(pe.repairDays) > 0 && idx.pathConfEnabledLocked(name) {
			return true
		}
	}
	return false
}

// pathConfEnabledLocked reports whether pathName is enabled in pathConfs.
// Missing / unknown config is treated as enabled (do not suppress work).
func (idx *Index) pathConfEnabledLocked(pathName string) bool {
	if idx.pathConfs == nil || pathName == "" {
		return true
	}
	pc, _, err := conf.FindPathConf(idx.pathConfs, pathName)
	if err != nil || pc == nil {
		return true
	}
	return pc.Enabled
}

func (idx *Index) pathNeedsRebuild(pathName string) bool {
	idx.mutex.RLock()
	defer idx.mutex.RUnlock()
	pe := idx.paths[pathName]
	return pe == nil || (pe.checkedDisk && !pe.complete)
}

func (idx *Index) pathHasDayRepairs(pathName string) bool {
	idx.mutex.RLock()
	defer idx.mutex.RUnlock()
	pe := idx.paths[pathName]
	return pe != nil && len(pe.repairDays) > 0
}

// MarkNeedsRebuild forces the next ReconcileAll to rebuild pathName from disk.
func (idx *Index) MarkNeedsRebuild(pathName string) {
	if pathName == "" {
		return
	}
	idx.mutex.Lock()
	defer idx.mutex.Unlock()
	pe := idx.ensurePathLocked(pathName)
	pe.complete = false
	pe.checkedDisk = true
	pe.repairDays = nil
}

// MarkAllNeedsRebuild forces rebuild of every enabled known path.
// Returns how many were marked.
func (idx *Index) MarkAllNeedsRebuild() int {
	idx.mutex.Lock()
	defer idx.mutex.Unlock()
	n := 0
	for name, pe := range idx.paths {
		if pe == nil || !idx.pathConfEnabledLocked(name) {
			continue
		}
		pe.complete = false
		pe.checkedDisk = true
		n++
	}
	return n
}

// NeedsRebuildCount returns how many loaded paths are marked incomplete.
func (idx *Index) NeedsRebuildCount() int {
	return len(idx.NeedsRebuildPaths())
}

// NeedsRebuildPaths returns sorted path names marked incomplete.
// Disabled paths are omitted so the rebuild worker does not spin on them.
func (idx *Index) NeedsRebuildPaths() []string {
	idx.mutex.RLock()
	defer idx.mutex.RUnlock()
	out := make([]string, 0)
	for name, pe := range idx.paths {
		if pe == nil || !pe.checkedDisk || pe.complete {
			continue
		}
		if !idx.pathConfEnabledLocked(name) {
			continue
		}
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

func (idx *Index) setProgressPath(pathName string) {
	idx.progressMu.Lock()
	idx.progressPath = pathName
	idx.progressMu.Unlock()
}

// ProgressPath returns the path currently being reconciled, if any.
func (idx *Index) ProgressPath() string {
	idx.progressMu.RLock()
	defer idx.progressMu.RUnlock()
	return idx.progressPath
}

func (idx *Index) applyJournal(pathName, common string, ops []dvrJournalOp) {
	idx.mutex.Lock()
	defer idx.mutex.Unlock()
	pe := idx.paths[pathName]
	if pe == nil {
		return
	}
	for _, op := range ops {
		switch op.Op {
		case dvrOpCodec:
			id := int(op.CodecID)
			if id <= 0 {
				continue
			}
			for len(pe.internedTracks) < id {
				pe.internedTracks = append(pe.internedTracks, nil)
			}
			pe.internedTracks[id-1] = op.Tracks
			if pe.persist != nil {
				pe.persist.savedCodec[op.CodecID] = struct{}{}
			}
		case dvrOpUpsert:
			fpath := dvrAbsPath(common, op.Seg.Rel)
			idx.addLocked(pe, fpath, op.Seg.Start)
			idx.applySegMetaLocked(pe, fpath, op.Seg)
		case dvrOpDelete:
			idx.removeRelLocked(pe, op.Seg.Rel)
		}
	}
}

func (idx *Index) applySegMetaLocked(pe *pathIndex, fpath string, rec dvrSegRec) {
	name := filepath.Base(fpath)
	seg, ok := pe.byName[name]
	if !ok {
		return
	}
	meta := fmp4SegMeta{Duration: rec.Duration, MoofCount: rec.Moof, codecID: rec.CodecID, Ready: rec.Ready}
	if !meta.Ready && (meta.Duration > 0 || meta.MoofCount > 0 || meta.codecID > 0) {
		meta.Ready = true
	}
	seg.fmp4 = meta
	seg.codecs = &pe.internedTracks
	if meta.Ready {
		// Already accounted in meta/day journals loaded from disk.
		seg.countedInMeta = true
	}
	pe.rangesOK = false
}

// testHookCommitDayJournal observes the live journal fd at the moment a day
// file is replaced. Tests use it to prove the handle is closed only for that
// file, not for the whole rebuild. Nil in production.
var testHookCommitDayJournal func(path string, journal *os.File, rewriting bool)

// commitDayJournal replaces one day journal. The live recording handle is
// closed only when it points at this file, and only until the rename returns.
// Segments that completed during the directory walk and are already in RAM are
// merged into the new file so they are not dropped with the old journal.
func (idx *Index) commitDayJournal(
	pathName, day, common, journalPath string,
	hash uint64,
	segs []*IndexedSegment,
	codecs [][]*fmp4.InitTrack,
) (dvrSnapshot, error) {
	idx.mutex.Lock()
	if pe := idx.paths[pathName]; pe != nil {
		segs = mergeLiveDaySegsLocked(pe, day, common, segs, &codecs)
	}
	sort.Slice(segs, func(i, j int) bool { return segs[i].Start.Before(segs[j].Start) })
	snap := snapshotFromSegs(hash, common, segs, codecs)
	// Detach under the same lock as the merge. Otherwise a segment can land in
	// the old journal after the snapshot was taken and disappear on rename.
	release, f, needSync := idx.detachJournalLocked(pathName, journalPath)
	idx.mutex.Unlock()
	if f != nil {
		if needSync {
			_ = f.Sync()
		}
		_ = f.Close()
	}
	defer release()
	if testHookCommitDayJournal != nil {
		idx.mutex.Lock()
		var journal *os.File
		rewriting := false
		if pe := idx.paths[pathName]; pe != nil && pe.persist != nil {
			journal = pe.persist.journal
			rewriting = pe.persist.rewriting
		}
		idx.mutex.Unlock()
		testHookCommitDayJournal(journalPath, journal, rewriting)
	}
	return snap, writeDayJournalFile(journalPath, hash, snap)
}

// detachJournalLocked marks the open journal for replacement. The mutex must
// be held. The returned file is closed by the caller, outside the lock.
func (idx *Index) detachJournalLocked(pathName, journalPath string) (release func(), f *os.File, needSync bool) {
	pe := idx.paths[pathName]
	if pe == nil || pe.persist == nil || !pe.persist.journalTargets(journalPath) {
		return func() {}, nil, false
	}
	pe.persist.rewriting = true
	pe.persist.ready = false
	f, needSync = pe.persist.takeJournal()
	return func() {
		idx.mutex.Lock()
		if pe := idx.paths[pathName]; pe != nil && pe.persist != nil {
			pe.persist.rewriting = false
		}
		idx.mutex.Unlock()
	}, f, needSync
}

// holdJournal closes the live fd when it refers to journalPath and keeps
// recording from reopening it until release. release is a no-op when this
// file was not the open journal.
func (idx *Index) holdJournal(pathName, journalPath string) (release func()) {
	idx.mutex.Lock()
	release, f, needSync := idx.detachJournalLocked(pathName, journalPath)
	idx.mutex.Unlock()
	if f != nil {
		if needSync {
			_ = f.Sync()
		}
		_ = f.Close()
	}
	return release
}

// mergeLiveDaySegsLocked appends ready in-RAM segments for day that the
// directory walk did not see. The caller holds idx.mutex.
func mergeLiveDaySegsLocked(
	pe *pathIndex,
	day, common string,
	segs []*IndexedSegment,
	codecs *[][]*fmp4.InitTrack,
) []*IndexedSegment {
	if pe == nil {
		return segs
	}
	seen := make(map[string]struct{}, len(segs))
	for _, s := range segs {
		if s == nil {
			continue
		}
		seen[s.Name()] = struct{}{}
	}
	for _, s := range pe.segments {
		if s == nil || !s.fmp4.Ready || dvrDayDate(s.Start) != day {
			continue
		}
		if common != "" && s.common != "" && s.common != common {
			continue
		}
		name := s.Name()
		if name == "" {
			continue
		}
		if _, ok := seen[name]; ok {
			continue
		}
		seen[name] = struct{}{}
		cp := *s
		if tracks := s.tracks(); len(tracks) > 0 && codecs != nil {
			internTracksInto(codecs, tracks)
			cp.fmp4.codecID = codecIDFrom(*codecs, tracks)
		}
		segs = append(segs, &cp)
	}
	return segs
}

// waitJournalRewriteLocked blocks until a day-journal replace finishes.
// The mutex must be held. It is released while waiting and held on return.
func (idx *Index) waitJournalRewriteLocked(pathName string) *pathIndex {
	for {
		pe := idx.paths[pathName]
		if pe == nil || pe.persist == nil || !pe.persist.rewriting {
			return pe
		}
		idx.mutex.Unlock()
		time.Sleep(time.Millisecond)
		idx.mutex.Lock()
	}
}

func (idx *Index) buildPathFromDir(
	pathName string,
	pathConf *conf.Path,
	stop <-chan struct{},
	slow bool,
) (inspected, added, removed int) {
	layouts := makeDvrLayouts(pathConf, pathName)
	if len(layouts) == 0 {
		return 0, 0, 0
	}
	formats := pathConf.RecordPathFormats()
	nominal := time.Duration(pathConf.RecordSegmentDuration)
	part := time.Duration(pathConf.RecordPartDuration)

	idx.mutex.Lock()
	pe := idx.ensurePathLocked(pathName)
	if pe.persist == nil {
		pe.persist = newDvrPersist(pathConf, pathName)
	} else {
		pe.persist.hash = dvrIndexHash(pathConf, pathName)
		pe.persist.ready = false
	}
	pe.setLayouts(layouts)
	pe.days = nil
	pe.diskDays = nil
	pe.diskRanges = nil
	pe.ranges = nil
	pe.rangesOK = false
	pe.complete = false
	pe.repairDays = nil
	pe.segments = nil
	pe.byName = make(map[string]*IndexedSegment)
	pe.pinnedDays = make(map[string]struct{})
	pe.internedTracks = nil
	for k := range idx.dayCache {
		if k.path == pathName {
			delete(idx.dayCache, k)
		}
	}
	hash := pe.persist.hash
	idx.mutex.Unlock()

	type recFile struct {
		fpath string
		start time.Time
	}

	finished := true
	nWalk := 0

	for i, layout := range layouts {
		if layout.common == "" {
			continue
		}
		walkRoot := layout.walkRoot(pathName)
		if walkRoot == "" {
			continue
		}
		layout.removeLegacyMonolith()
		raw := pathConf.RecordPath
		if i < len(formats) {
			raw = formats[i]
		}
		recordPath := recordstore.PathAddExtension(
			strings.ReplaceAll(raw, "%path", pathName),
			pathConf.RecordFormat,
		)
		recordPath, _ = filepath.Abs(recordPath)

		var curDay string
		var cur []recFile

		flush := func(day string, files []recFile) int {
			if day == "" || len(files) == 0 {
				return 0
			}
			sort.Slice(files, func(i, j int) bool { return files[i].start.Before(files[j].start) })
			segs := make([]*IndexedSegment, 0, len(files))
			var codecs [][]*fmp4.InitTrack
			newest := files[len(files)-1].fpath
			var tracks []*fmp4.InitTrack
			var inspectedMeta fmp4SegMeta
			if pathConf.RecordFormat == conf.RecordFormatFMP4 && newest != "" {
				if meta, tr, err := inspectFMP4Segment(newest); err == nil && meta.Ready {
					tracks = internTracksInto(&codecs, tr)
					inspectedMeta = meta
					inspected++
				}
			}
			for _, f := range files {
				seg := &IndexedSegment{
					Rel:    segmentRelFast(layout.common, f.fpath),
					Start:  f.start,
					common: layout.common,
				}
				segs = append(segs, seg)
			}
			if inspectedMeta.Ready {
				last := segs[len(segs)-1]
				last.fmp4 = inspectedMeta
				last.fmp4.codecID = codecIDFrom(codecs, tracks)
			}
			fillSegsMeta(segs, tracks, codecs, nominal, part)
			journalPath := layout.dayJournal(day)
			snap, err := idx.commitDayJournal(pathName, day, layout.common, journalPath, hash, segs, codecs)
			if err != nil {
				idx.logInfo("index io op=write-journal path=%s file=%s err=%v", pathName, journalPath, err)
				return 0
			}
			// Drop legacy MTXI snapshot so load uses journal as SoT.
			_ = os.Remove(layout.daySnap(day))
			idx.mutex.Lock()
			pe := idx.paths[pathName]
			if pe != nil {
				curN := 0
				for _, d := range pe.days {
					if d.Date == day {
						curN = int(d.NSeg)
						break
					}
				}
				pe.setDayNSeg(day, curN+len(snap.Segs))
				pe.setDiskDayNSeg(layout.common, day, len(snap.Segs))
				for _, rec := range snap.Segs {
					pe.appendDiskRange(layout.common, rec.Start, trustedSegDuration(rec.Duration, 0, nominal))
				}
			}
			idx.mutex.Unlock()
			return len(files)
		}

		tWalk := time.Now()
		nBefore := nWalk
		idx.logInfo("index io op=walk-start path=%s root=%s", pathName, walkRoot)
		walkErr := filepath.WalkDir(walkRoot, func(fpath string, info fs.DirEntry, err error) error {
			if err != nil {
				if os.IsNotExist(err) {
					return nil
				}
				return err
			}
			if stopped(stop) {
				return errReconcileStop
			}
			nWalk++
			if slow && nWalk%reconcileWalkBatch == 0 {
				if !sleepOrStop(stop, reconcileWalkPause) {
					return errReconcileStop
				}
			}
			if info.IsDir() || isDvrIndexFile(info.Name()) {
				return nil
			}
			var pa recordstore.Path
			if !pa.Decode(recordPath, fpath) {
				return nil
			}
			day := dvrDayDate(pa.Start)
			if curDay != "" && day != curDay {
				added += flush(curDay, cur)
				cur = cur[:0]
			}
			curDay = day
			cur = append(cur, recFile{fpath: fpath, start: pa.Start})
			return nil
		})
		idx.logInfo("index io op=walk file=%s entries=%d in %s err=%v",
			walkRoot, nWalk-nBefore, time.Since(tWalk), walkErr)
		if errors.Is(walkErr, errReconcileStop) {
			finished = false
			break
		}
		if walkErr != nil && !os.IsNotExist(walkErr) {
			return inspected, added, 0
		}
		if curDay != "" {
			added += flush(curDay, cur)
		}
	}
	if added == 0 {
		// Still mark complete when the walk finished, otherwise a forced
		// rebuild of an empty path would loop forever on the worker.
		if finished {
			idx.mutex.Lock()
			if pe := idx.paths[pathName]; pe != nil {
				pe.complete = true
				pe.checkedDisk = true
				pe.rangesOK = true
			}
			idx.mutex.Unlock()
		}
		return inspected, 0, 0
	}

	idx.mutex.Lock()
	last := ""
	if pe := idx.paths[pathName]; pe != nil {
		last = pe.lastDay()
	}
	idx.mutex.Unlock()
	today := dvrDayDate(time.Now())
	hotStart := time.Now().Add(-reconcileEdgeWindow)
	idx.mutex.RLock()
	var toPin []string
	if pe := idx.paths[pathName]; pe != nil {
		for _, d := range pe.days {
			if d.Date == today || d.Date == last || dayOverlapsWindow(d.Date, hotStart, time.Now().Add(time.Second)) {
				toPin = append(toPin, d.Date)
			}
		}
	}
	idx.mutex.RUnlock()
	for _, day := range toPin {
		idx.pinDay(pathName, day)
	}
	idx.evictStalePinned(pathName)
	if today != "" {
		hasToday := false
		idx.mutex.RLock()
		if pe := idx.paths[pathName]; pe != nil {
			for _, d := range pe.days {
				if d.Date == today {
					hasToday = true
					break
				}
			}
		}
		idx.mutex.RUnlock()
		if hasToday {
			idx.bindPersist(pathName, today)
		}
	}
	idx.rebuildRangesFromDayFiles(pathName, true)
	if finished {
		idx.mutex.Lock()
		if pe := idx.paths[pathName]; pe != nil {
			pe.complete = true
			pe.checkedDisk = true
			pe.rangesOK = true
		}
		idx.mutex.Unlock()
	}
	return inspected, added, 0
}

// rebuildRepairDays rebuilds only the listed (disk, day) indexes from media files.
func (idx *Index) rebuildRepairDays(
	pathName string,
	pathConf *conf.Path,
	repairs []repairDay,
	stop <-chan struct{},
	slow bool,
) (inspected, added, removed int) {
	if len(repairs) == 0 {
		return 0, 0, 0
	}
	layouts := makeDvrLayouts(pathConf, pathName)
	if len(layouts) == 0 {
		return 0, 0, 0
	}
	formats := pathConf.RecordPathFormats()
	nominal := time.Duration(pathConf.RecordSegmentDuration)
	part := time.Duration(pathConf.RecordPartDuration)

	idx.mutex.Lock()
	pe := idx.ensurePathLocked(pathName)
	if pe.persist == nil {
		pe.persist = newDvrPersist(pathConf, pathName)
	}
	pe.setLayouts(layouts)
	hash := pe.persist.hash
	idx.mutex.Unlock()

	type recFile struct {
		fpath string
		start time.Time
	}

	nWalk := 0
	for ri, rep := range repairs {
		if stopped(stop) {
			idx.mutex.Lock()
			if pe := idx.paths[pathName]; pe != nil {
				pe.repairDays = append(pe.repairDays, repairs[ri:]...)
			}
			idx.mutex.Unlock()
			return inspected, added, removed
		}
		var layout dvrPathLayout
		layoutIdx := -1
		for i, l := range layouts {
			if l.common == rep.common {
				layout = l
				layoutIdx = i
				break
			}
		}
		if layout.common == "" {
			continue
		}
		raw := pathConf.RecordPath
		if layoutIdx >= 0 && layoutIdx < len(formats) {
			raw = formats[layoutIdx]
		}
		recordPath := recordstore.PathAddExtension(
			strings.ReplaceAll(raw, "%path", pathName),
			pathConf.RecordFormat,
		)
		recordPath, _ = filepath.Abs(recordPath)
		walkRoot := layout.walkRoot(pathName)
		if layout.dateDir {
			dayRoot := filepath.Join(walkRoot, rep.day)
			if info, err := os.Stat(dayRoot); err == nil && info.IsDir() {
				walkRoot = dayRoot
			}
		}
		var files []recFile
		tWalk := time.Now()
		nBefore := nWalk
		idx.logInfo("index io op=walk-start path=%s root=%s day=%s", pathName, walkRoot, rep.day)
		walkErr := filepath.WalkDir(walkRoot, func(fpath string, info fs.DirEntry, err error) error {
			if err != nil {
				if os.IsNotExist(err) {
					return nil
				}
				return err
			}
			if stopped(stop) {
				return errReconcileStop
			}
			nWalk++
			if slow && nWalk%reconcileWalkBatch == 0 {
				if !sleepOrStop(stop, reconcileWalkPause) {
					return errReconcileStop
				}
			}
			if info.IsDir() {
				if layout.dateDir && info.Name() != rep.day && isDayDirName(info.Name()) {
					return filepath.SkipDir
				}
				return nil
			}
			if isDvrIndexFile(info.Name()) {
				return nil
			}
			var pa recordstore.Path
			if !pa.Decode(recordPath, fpath) {
				return nil
			}
			if dvrDayDate(pa.Start) != rep.day {
				return nil
			}
			files = append(files, recFile{fpath: fpath, start: pa.Start})
			return nil
		})
		idx.logInfo("index io op=walk file=%s entries=%d in %s err=%v",
			walkRoot, nWalk-nBefore, time.Since(tWalk), walkErr)
		if errors.Is(walkErr, errReconcileStop) || stopped(stop) {
			idx.mutex.Lock()
			if pe := idx.paths[pathName]; pe != nil {
				pe.repairDays = append(pe.repairDays, repairs[ri:]...)
			}
			idx.mutex.Unlock()
			return inspected, added, removed
		}
		if len(files) == 0 {
			journalPath := layout.dayJournal(rep.day)
			// Windows refuses to delete a journal this process still has open.
			release := idx.holdJournal(pathName, journalPath)
			_ = os.Remove(journalPath)
			_ = os.Remove(layout.daySnap(rep.day))
			_ = os.Remove(layout.dayPack(rep.day))
			release()
			idx.mutex.Lock()
			if pe := idx.paths[pathName]; pe != nil {
				pe.setDiskDayNSeg(layout.common, rep.day, 0)
				n := 0
				for _, l := range pe.allLayouts() {
					if pe.diskDays[l.common] != nil {
						n += pe.diskDays[l.common][rep.day]
					}
				}
				if n == 0 {
					pe.removeDay(rep.day)
				}
				delete(idx.dayCache, dayCacheKey{path: pathName, day: rep.day})
			}
			idx.mutex.Unlock()
			continue
		}
		sort.Slice(files, func(i, j int) bool { return files[i].start.Before(files[j].start) })
		segs := make([]*IndexedSegment, 0, len(files))
		var codecs [][]*fmp4.InitTrack
		newest := files[len(files)-1].fpath
		var tracks []*fmp4.InitTrack
		var inspectedMeta fmp4SegMeta
		if pathConf.RecordFormat == conf.RecordFormatFMP4 && newest != "" {
			if meta, tr, err := inspectFMP4Segment(newest); err == nil && meta.Ready {
				tracks = internTracksInto(&codecs, tr)
				inspectedMeta = meta
				inspected++
			}
		}
		for _, f := range files {
			segs = append(segs, &IndexedSegment{
				Rel:    segmentRelFast(layout.common, f.fpath),
				Start:  f.start,
				common: layout.common,
			})
		}
		if inspectedMeta.Ready {
			last := segs[len(segs)-1]
			last.fmp4 = inspectedMeta
			last.fmp4.codecID = codecIDFrom(codecs, tracks)
		}
		fillSegsMeta(segs, tracks, codecs, nominal, part)
		journalPath := layout.dayJournal(rep.day)
		snap, err := idx.commitDayJournal(pathName, rep.day, layout.common, journalPath, hash, segs, codecs)
		if err != nil {
			idx.logInfo("index io op=write-journal path=%s file=%s err=%v", pathName, journalPath, err)
			idx.mutex.Lock()
			if pe := idx.paths[pathName]; pe != nil {
				pe.repairDays = append(pe.repairDays, rep)
			}
			idx.mutex.Unlock()
			continue
		}
		_ = os.Remove(layout.daySnap(rep.day))
		added += len(files)
		needPin := false
		idx.mutex.Lock()
		if pe := idx.paths[pathName]; pe != nil {
			pe.setDiskDayNSeg(layout.common, rep.day, len(snap.Segs))
			total := 0
			for _, l := range pe.allLayouts() {
				if pe.diskDays[l.common] != nil {
					total += pe.diskDays[l.common][rep.day]
				}
			}
			pe.setDayNSeg(rep.day, total)
			for _, rec := range snap.Segs {
				pe.appendDiskRange(layout.common, rec.Start, trustedSegDuration(rec.Duration, 0, nominal))
			}
			delete(idx.dayCache, dayCacheKey{path: pathName, day: rep.day})
			needPin = pe.dayIsPinned(rep.day) || rep.day == pe.openDay || rep.day == dvrDayDate(time.Now())
		}
		idx.mutex.Unlock()
		if needPin {
			idx.pinDay(pathName, rep.day)
		}
	}
	idx.rebuildRangesFromDayFiles(pathName, true)
	idx.writeMeta(pathName)
	return inspected, added, removed
}

func (idx *Index) reconcilePathEdges(
	pathName string,
	pathConf *conf.Path,
	stop <-chan struct{},
	slow bool,
) (inspected, added, removed int) {
	idx.mutex.Lock()
	pe := idx.paths[pathName]
	if pe == nil {
		idx.mutex.Unlock()
		return 0, 0, 0
	}
	if !pe.complete && len(pe.segments) == 0 {
		idx.mutex.Unlock()
		return 0, 0, 0
	}
	idx.ensurePersistLocked(pathName, pe)
	nominal := pe.segmentDuration
	if nominal <= 0 {
		nominal = time.Duration(pathConf.RecordSegmentDuration)
	}
	if nominal <= 0 {
		nominal = time.Hour
	}
	part := time.Duration(pathConf.RecordPartDuration)
	deleteAfter := time.Duration(pathConf.RecordDeleteAfter)
	idx.mutex.Unlock()

	removed += idx.pruneExpired(pathName, deleteAfter)
	removed += idx.dropMissingOldEdge(pathName, stop)
	if stopped(stop) {
		idx.compactPathIfDirty(pathName, added > 0 || removed > 0)
		return inspected, added, removed
	}

	n, ins, drop := idx.adoptNewEdge(pathName, pathConf, nominal, part, stop, slow)
	added += n
	inspected += ins
	removed += drop
	idx.evictStalePinned(pathName)
	idx.compactPathIfDirty(pathName, added > 0 || inspected > 0 || removed > 0)
	return inspected, added, removed
}

func (idx *Index) pruneExpired(pathName string, deleteAfter time.Duration) int {
	if deleteAfter <= 0 {
		return 0
	}
	cutoff := time.Now().Add(-deleteAfter)
	idx.mutex.Lock()
	pe := idx.paths[pathName]
	if pe == nil {
		idx.mutex.Unlock()
		return 0
	}
	removed := 0
	var dropDays []string
	for len(pe.days) > 0 {
		d := pe.days[0]
		t, err := time.ParseInLocation("2006-01-02", d.Date, time.Local)
		if err != nil {
			break
		}
		if t.Add(24 * time.Hour).After(cutoff) {
			break
		}
		dropDays = append(dropDays, d.Date)
		removed += int(d.NSeg)
		pe.days = pe.days[1:]
	}
	pe.ranges = trimRangesBefore(pe.ranges, cutoff)
	pe.rangesOK = true
	layouts := append([]dvrPathLayout(nil), pe.allLayouts()...)
	for len(pe.segments) > 0 {
		seg := pe.segments[0]
		if !seg.Start.Before(cutoff) {
			break
		}
		idx.persistDeleteLocked(pe, pathName, seg.Fpath(), dvrDayDate(seg.Start))
		idx.removeRelLocked(pe, seg.Rel)
		removed++
	}
	idx.mutex.Unlock()
	for _, day := range dropDays {
		for _, layout := range layouts {
			_ = os.Remove(layout.daySnap(day))
			_ = os.Remove(layout.dayJournal(day))
			_ = os.Remove(layout.dayPack(day))
			if layout.dateDir {
				_ = os.Remove(filepath.Join(layout.common, day))
			}
		}
		idx.mutex.Lock()
		if pe := idx.paths[pathName]; pe != nil {
			idx.unpinDayLocked(pe, day)
			idx.dropDayCacheKeyLocked(pathName, day)
		}
		idx.mutex.Unlock()
	}
	return removed
}

func (idx *Index) dropMissingOldEdge(pathName string, stop <-chan struct{}) int {
	removed := 0
	var windowEnd time.Time
	for {
		if stopped(stop) {
			return removed
		}
		idx.mutex.RLock()
		pe := idx.paths[pathName]
		if pe == nil || len(pe.segments) == 0 {
			idx.mutex.RUnlock()
			return removed
		}
		seg := pe.segments[0]
		fpath := seg.Fpath()
		start := seg.Start
		idx.mutex.RUnlock()
		if windowEnd.IsZero() {
			windowEnd = start.Add(reconcileEdgeWindow)
		}
		if start.After(windowEnd) {
			return removed
		}
		err := fileExists(fpath)
		if err == nil {
			return removed
		}
		if !os.IsNotExist(err) {
			return removed
		}
		idx.mutex.Lock()
		pe = idx.paths[pathName]
		if pe != nil {
			day := ""
			if seg, ok := pe.byName[filepath.Base(fpath)]; ok {
				day = dvrDayDate(seg.Start)
			}
			idx.persistDeleteLocked(pe, pathName, fpath, day)
			idx.removeRelLocked(pe, dvrRelPath(pe.commonPath, fpath))
			removed++
		}
		idx.mutex.Unlock()
	}
}

func (idx *Index) adoptNewEdge(
	pathName string,
	pathConf *conf.Path,
	nominal, part time.Duration,
	stop <-chan struct{},
	slow bool,
) (added, inspected, removed int) {
	if nominal <= 0 {
		nominal = time.Second
	}

	idx.mutex.RLock()
	pe := idx.paths[pathName]
	if pe == nil {
		idx.mutex.RUnlock()
		return 0, 0, 0
	}
	hasRAM := len(pe.segments) > 0
	lastDay := pe.lastDay()
	complete := pe.complete
	idx.mutex.RUnlock()
	if !hasRAM && !complete {
		return 0, 0, 0
	}

	lastStart, lastPath, ok := idx.lastIndexedEdge(pathName, lastDay)
	if !ok {
		return 0, 0, 0
	}
	tailLimit := lastStart.Add(-reconcileEdgeWindow)

	for {
		if stopped(stop) {
			return added, inspected, removed
		}
		lastStart, lastPath, ok = idx.lastIndexedEdge(pathName, lastDay)
		if !ok {
			return added, inspected, removed
		}
		err := fileExists(lastPath)
		if err == nil {
			break
		}
		if !os.IsNotExist(err) {
			return added, inspected, removed
		}
		if lastStart.Before(tailLimit) {
			break
		}
		idx.mutex.Lock()
		pe = idx.paths[pathName]
		if pe != nil {
			day := dvrDayDate(lastStart)
			idx.persistDeleteLocked(pe, pathName, lastPath, day)
			idx.removeRelLocked(pe, dvrRelPath(pe.commonPath, lastPath))
			removed++
		}
		idx.mutex.Unlock()
	}

	now := time.Now()
	windows := [][2]time.Time{{lastStart.Add(nominal), minTime(now, lastStart.Add(reconcileEdgeWindow))}}
	if now.Sub(lastStart) > reconcileEdgeWindow {
		windows = append(windows, [2]time.Time{now.Add(-reconcileEdgeWindow), now})
	}

	added += idx.adoptWindowsFromDirs(pathName, pathConf, windows, nominal, part, stop, slow)
	return added, inspected, removed
}

func (idx *Index) lastIndexedEdge(pathName, lastDay string) (time.Time, string, bool) {
	idx.mutex.RLock()
	pe := idx.paths[pathName]
	if pe != nil && len(pe.segments) > 0 {
		last := pe.segments[len(pe.segments)-1]
		start, fpath := last.Start, last.Fpath()
		idx.mutex.RUnlock()
		return start, fpath, true
	}
	idx.mutex.RUnlock()
	if lastDay == "" {
		return time.Time{}, "", false
	}
	segs := idx.segsForDay(pathName, lastDay)
	if len(segs) == 0 {
		return time.Time{}, "", false
	}
	last := segs[len(segs)-1]
	return last.Start, last.Fpath(), true
}

// adoptWindowsFromDirs picks up segments the index does not know yet, by
// listing directories: one readdir per disk and day instead of a stat per
// possible segment start. Probing by timestamp cost 17280 stats per camera for
// a 24 h window of 5 s segments, which is what made startup on dozens of
// cameras take minutes of pure metadata I/O. It also could not find much:
// recordPath must contain %f, and real starts are cut on keyframes, so a
// timestamp stepped by segment duration almost never matches a file name.
func (idx *Index) adoptWindowsFromDirs(
	pathName string,
	pathConf *conf.Path,
	windows [][2]time.Time,
	nominal, part time.Duration,
	stop <-chan struct{},
	slow bool,
) int {
	if len(windows) == 0 || pathConf == nil {
		return 0
	}
	ext := ".mp4"
	if pathConf.RecordFormat == conf.RecordFormatMPEGTS {
		ext = ".ts"
	}

	days := windowDays(windows)
	added := 0
	formats := pathConf.RecordPathFormats()
	for i, layout := range makeDvrLayouts(pathConf, pathName) {
		root := layout.walkRoot(pathName)
		if layout.common == "" || root == "" {
			continue
		}
		raw := pathConf.RecordPath
		if i < len(formats) {
			raw = formats[i]
		}
		format := recordstore.PathAddExtension(
			strings.ReplaceAll(raw, "%path", pathName),
			pathConf.RecordFormat,
		)
		format, _ = filepath.Abs(format)

		sc := edgeScan{
			pathName: pathName,
			pathConf: pathConf,
			format:   format,
			ext:      ext,
			windows:  windows,
			nominal:  nominal,
			part:     part,
		}

		if layout.dateDir {
			for _, day := range days {
				if stopped(stop) {
					return added
				}
				added += idx.adoptDirSegments(sc, filepath.Join(root, dvrDayDate(day)), stop, slow)
			}
			continue
		}
		// One flat directory holds the whole retention window, so narrow by
		// name before paying for a decode. A template whose basename does not
		// start with the date yields no prefix for some day, and then the
		// whole filter has to be dropped rather than applied partially.
		for _, day := range days {
			p := dayNamePrefix(format, day)
			if p == "" {
				sc.prefixes = nil
				break
			}
			sc.prefixes = append(sc.prefixes, p)
		}
		added += idx.adoptDirSegments(sc, root, stop, slow)
	}
	return added
}

type edgeScan struct {
	pathName string
	pathConf *conf.Path
	format   string
	ext      string
	// prefixes limits which basenames are worth decoding. Empty accepts all.
	prefixes []string
	windows  [][2]time.Time
	nominal  time.Duration
	part     time.Duration
}

// windowDays returns local midnights of every day the windows touch.
func windowDays(windows [][2]time.Time) []time.Time {
	seen := make(map[string]struct{})
	var out []time.Time
	for _, w := range windows {
		if w[0].IsZero() || w[1].IsZero() || w[0].After(w[1]) {
			continue
		}
		from := w[0].In(time.Local)
		day := time.Date(from.Year(), from.Month(), from.Day(), 0, 0, 0, 0, time.Local)
		for ; !day.After(w[1]) && len(out) <= 32; day = day.AddDate(0, 0, 1) {
			date := dvrDayDate(day)
			if _, ok := seen[date]; ok {
				continue
			}
			seen[date] = struct{}{}
			out = append(out, day)
		}
	}
	return out
}

// dayNamePrefix is the basename prefix every segment recorded on day shares.
// Found by encoding the first and last instant of the day and keeping the
// common head, so it works for any template including %s.
func dayNamePrefix(format string, day time.Time) string {
	lo := filepath.Base(recordstore.Path{Start: day}.Encode(format))
	hi := filepath.Base(recordstore.Path{
		Start: day.AddDate(0, 0, 1).Add(-time.Microsecond),
	}.Encode(format))
	n := 0
	for n < len(lo) && n < len(hi) && lo[n] == hi[n] {
		n++
	}
	return lo[:n]
}

func (idx *Index) adoptDirSegments(sc edgeScan, dir string, stop <-chan struct{}, slow bool) int {
	f, err := os.Open(dir)
	if err != nil {
		return 0
	}
	defer f.Close()

	added, work := 0, 0
	for {
		// Streamed rather than os.ReadDir: a flat camera directory holds the
		// whole retention window and must not be sorted into memory to look at
		// a 24 h edge. Throttling counts adoptions, not directory entries:
		// pausing per entry would take hours on such a directory.
		ents, readErr := f.ReadDir(reconcileReadDirBatch)
		for _, e := range ents {
			if stopped(stop) {
				return added
			}
			name := e.Name()
			if e.IsDir() || !strings.HasSuffix(name, sc.ext) || !nameHasPrefix(name, sc.prefixes) {
				continue
			}
			fpath := filepath.Join(dir, name)
			var pa recordstore.Path
			if !pa.Decode(sc.format, fpath) || !timeInWindows(pa.Start, sc.windows) {
				continue
			}
			if _, ok := idx.FindByName(sc.pathName, name); ok {
				continue
			}
			work++
			if slow && work%reconcileWalkBatch == 0 && !sleepOrStop(stop, reconcileWalkPause) {
				return added
			}
			if idx.adoptDiskSegment(sc.pathName, sc.pathConf, fpath, pa.Start, sc.nominal, sc.part) {
				added++
			}
		}
		if readErr != nil || len(ents) == 0 {
			return added
		}
	}
}

func nameHasPrefix(name string, prefixes []string) bool {
	if len(prefixes) == 0 {
		return true
	}
	for _, p := range prefixes {
		if strings.HasPrefix(name, p) {
			return true
		}
	}
	return false
}

func timeInWindows(t time.Time, windows [][2]time.Time) bool {
	for _, w := range windows {
		if !t.Before(w[0]) && !t.After(w[1]) {
			return true
		}
	}
	return false
}

func (idx *Index) adoptDiskSegment(
	pathName string,
	pathConf *conf.Path,
	fpath string,
	start time.Time,
	nominal, part time.Duration,
) bool {
	idx.Add(pathName, fpath, start)
	tracks := idx.internedTracksOf(pathName)
	meta := fmp4SegMeta{
		Duration:  nominal,
		MoofCount: estimateMoofCount(nominal, part, nominal),
		Ready:     true,
	}
	if pathConf.RecordFormat == conf.RecordFormatFMP4 && len(tracks) == 0 {
		if ins, tr, err := inspectFMP4Segment(fpath); err == nil && ins.Ready {
			meta = ins
			tracks = tr
		}
	}
	idx.SetFMP4Meta(pathName, fpath, meta, tracks)
	idx.PersistUpsert(pathName, fpath)
	return true
}

func (idx *Index) fillMetaFromGaps(pathName string, nominal, part time.Duration) {
	idx.mutex.Lock()
	defer idx.mutex.Unlock()
	pe := idx.paths[pathName]
	if pe == nil {
		return
	}
	var tracks []*fmp4.InitTrack
	for i := len(pe.internedTracks) - 1; i >= 0; i-- {
		if len(pe.internedTracks[i]) > 0 {
			tracks = pe.internedTracks[i]
			break
		}
	}
	if nominal <= 0 {
		nominal = pe.segmentDuration
	}
	cap := segDurationCap(nominal)
	for i, seg := range pe.segments {
		var nextDelta time.Duration
		if i+1 < len(pe.segments) {
			nextDelta = pe.segments[i+1].Start.Sub(seg.Start)
		}
		dur := trustedSegDuration(seg.fmp4.Duration, nextDelta, nominal)
		if !seg.fmp4.Ready || seg.fmp4.Duration == 0 || seg.fmp4.Duration > cap || (seg.fmp4.codecID == 0 && tracks != nil) {
			if seg.fmp4.MoofCount == 0 {
				seg.fmp4.MoofCount = estimateMoofCount(dur, part, nominal)
			}
			seg.fmp4.Duration = dur
			if seg.fmp4.codecID == 0 && tracks != nil {
				seg.fmp4.codecID = internCodecID(pe, internTracks(pe, tracks))
			}
			seg.fmp4.Ready = true
			pe.rangesOK = false
		}
	}
}

func (idx *Index) internedTracksOf(pathName string) []*fmp4.InitTrack {
	idx.mutex.RLock()
	defer idx.mutex.RUnlock()
	pe := idx.paths[pathName]
	if pe == nil {
		return nil
	}
	for i := len(pe.internedTracks) - 1; i >= 0; i-- {
		if len(pe.internedTracks[i]) > 0 {
			return pe.internedTracks[i]
		}
	}
	return nil
}

func estimateMoofCount(duration, part, nominal time.Duration) uint32 {
	if duration <= 0 {
		duration = nominal
	}
	step := part
	if step <= 0 {
		step = time.Second
	}
	if duration <= 0 {
		return 1
	}
	n := uint32((duration + step/2) / step)
	if n == 0 {
		n = 1
	}
	return n
}

func fileExists(fpath string) error {
	if fpath == "" {
		return os.ErrNotExist
	}
	_, err := os.Stat(fpath)
	return err
}

func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

func (idx *Index) compactPathIfDirty(pathName string, dirty bool) {
	if dirty {
		// Journal stays open mid-day; only refresh meta for recording_status.
		idx.writeMeta(pathName)
	}
}

func stopped(stop <-chan struct{}) bool {
	if stop == nil {
		return false
	}
	select {
	case <-stop:
		return true
	default:
		return false
	}
}

func sleepOrStop(stop <-chan struct{}, d time.Duration) bool {
	if d <= 0 {
		return !stopped(stop)
	}
	if stop == nil {
		time.Sleep(d)
		return true
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-stop:
		return false
	case <-t.C:
		return true
	}
}

// SegmentCount returns the number of indexed segments across all paths.
func (idx *Index) SegmentCount() int {
	idx.mutex.RLock()
	defer idx.mutex.RUnlock()
	n := 0
	for name := range idx.paths {
		n += idx.pathSegmentCountLocked(name)
	}
	return n
}

func (idx *Index) pathSegmentCount(pathName string) int {
	idx.mutex.RLock()
	defer idx.mutex.RUnlock()
	return idx.pathSegmentCountLocked(pathName)
}

func (idx *Index) pathSegmentCountLocked(pathName string) int {
	pe := idx.paths[pathName]
	if pe == nil {
		return 0
	}
	if pe.complete && len(pe.days) > 0 {
		n := 0
		for _, d := range pe.days {
			n += int(d.NSeg)
		}
		return n
	}
	return len(pe.segments)
}

// SetFMP4Meta stores inspected fMP4 playlist metadata for a segment.
func (idx *Index) SetFMP4Meta(pathName, fpath string, meta fmp4SegMeta, tracks ...[]*fmp4.InitTrack) {
	if pathName == "" || fpath == "" || !meta.Ready {
		return
	}
	name := filepath.Base(fpath)

	idx.mutex.Lock()
	defer idx.mutex.Unlock()

	pe := idx.paths[pathName]
	if pe == nil {
		return
	}
	seg, ok := pe.byName[name]
	if !ok {
		return
	}
	var tr []*fmp4.InitTrack
	if len(tracks) > 0 {
		tr = tracks[0]
	}
	if interned := internTracks(pe, metaTracks(meta, tr)); len(interned) > 0 {
		meta.codecID = internCodecID(pe, interned)
	}
	common := pe.commonFor(fpath)
	seg.Rel = segmentRelFast(common, fpath)
	seg.common = common
	seg.codecs = &pe.internedTracks
	if len(meta.Chunks) < 2 && len(seg.fmp4.Chunks) > 1 {
		meta.Chunks = seg.fmp4.Chunks
		meta.Size = seg.fmp4.Size
	}
	seg.fmp4 = meta
	pe.rangesOK = false
}

func metaTracks(meta fmp4SegMeta, tracks []*fmp4.InitTrack) []*fmp4.InitTrack {
	if len(tracks) > 0 {
		return tracks
	}
	return codecTracks(nil, meta.codecID)
}

func internTracks(pe *pathIndex, tracks []*fmp4.InitTrack) []*fmp4.InitTrack {
	if pe == nil || len(tracks) == 0 {
		return tracks
	}
	for _, existing := range pe.internedTracks {
		if len(existing) == 0 {
			continue
		}
		if fmp4TracksCompatible(existing, tracks) {
			return existing
		}
	}
	pe.internedTracks = append(pe.internedTracks, tracks)
	return tracks
}

func internCodecID(pe *pathIndex, tracks []*fmp4.InitTrack) uint8 {
	if pe == nil || len(tracks) == 0 {
		return 0
	}
	for i, existing := range pe.internedTracks {
		if len(existing) == 0 {
			continue
		}
		if sameTracksPtr(existing, tracks) || fmp4TracksCompatible(existing, tracks) {
			return uint8(i + 1)
		}
	}
	return 0
}

func sameTracksPtr(a, b []*fmp4.InitTrack) bool {
	return len(a) > 0 && len(b) > 0 && len(a) == len(b) && &a[0] == &b[0]
}

func (idx *Index) addLocked(pe *pathIndex, fpath string, start time.Time) {
	if pe == nil || fpath == "" || start.IsZero() {
		return
	}
	name := filepath.Base(fpath)
	common := pe.commonFor(fpath)
	if existing, ok := pe.byName[name]; ok {
		existing.Rel = segmentRelFast(common, fpath)
		existing.common = common
		existing.codecs = &pe.internedTracks
		if !existing.Start.Equal(start) {
			existing.Start = start
			sort.Slice(pe.segments, func(i, j int) bool {
				return pe.segments[i].Start.Before(pe.segments[j].Start)
			})
			pe.rangesOK = false
		}
		return
	}

	seg := bindSeg(pe, fpath, start)
	pe.byName[name] = seg
	i := sort.Search(len(pe.segments), func(i int) bool {
		return !pe.segments[i].Start.Before(start)
	})
	pe.segments = append(pe.segments, nil)
	copy(pe.segments[i+1:], pe.segments[i:])
	pe.segments[i] = seg
	pe.rangesOK = false
}

func (idx *Index) removeRelLocked(pe *pathIndex, rel string) {
	if pe == nil || rel == "" {
		return
	}
	name := filepath.Base(rel)
	seg, ok := pe.byName[name]
	if !ok {
		return
	}
	if pe.commonPath != "" {
		want := dvrAbsPath(pe.commonPath, rel)
		if seg.Fpath() != want && seg.Name() != name {
			return
		}
	}
	delete(pe.byName, name)
	for i, s := range pe.segments {
		if s == seg {
			pe.segments = append(pe.segments[:i], pe.segments[i+1:]...)
			break
		}
	}
	pe.rangesOK = false
	forgetFMP4FileCaches(seg.Fpath())
}

func (idx *Index) compactPath(pathName string) {
	idx.sealOpenDay(pathName)
	idx.writeMeta(pathName)
}

func (idx *Index) persistCodecsLocked(pe *pathIndex) {
	if pe == nil || pe.persist == nil || !pe.persist.ready {
		return
	}
	for i, tracks := range pe.internedTracks {
		id := uint8(i + 1)
		if _, ok := pe.persist.savedCodec[id]; ok {
			continue
		}
		if err := pe.persist.writeOp(dvrJournalOp{Op: dvrOpCodec, CodecID: id, Tracks: tracks}); err != nil {
			return
		}
		pe.persist.savedCodec[id] = struct{}{}
	}
}

// PersistUpsert writes a completed segment to the per-path journal.
func (idx *Index) PersistUpsert(pathName, fpath string) {
	idx.debug.noteUpsert()
	if pathName == "" || fpath == "" {
		return
	}
	idx.mutex.Lock()
	defer idx.mutex.Unlock()
	if !idx.persistOK {
		return
	}
	pe := idx.paths[pathName]
	if pe == nil {
		return
	}
	name := filepath.Base(fpath)
	seg, ok := pe.byName[name]
	if !ok || !seg.fmp4.Ready {
		return
	}
	day := dvrDayDate(seg.Start)
	if pe.openDay != day && pe.openDay != "" {
		idx.mutex.Unlock()
		idx.compactOpenDay(pathName)
		idx.mutex.Lock()
		pe = idx.paths[pathName]
		if pe == nil {
			return
		}
		seg, ok = pe.byName[name]
		if !ok || !seg.fmp4.Ready {
			return
		}
	}
	pe = idx.waitJournalRewriteLocked(pathName)
	if pe == nil {
		return
	}
	seg, ok = pe.byName[name]
	if !ok || !seg.fmp4.Ready {
		return
	}
	day = dvrDayDate(seg.Start)
	idx.bindPersistLocked(pathName, pe, day, fpath)
	if pe.persist == nil || !pe.persist.ready {
		return
	}
	idx.persistCodecsLocked(pe)
	rec := dvrSegRec{
		Rel:      seg.Rel,
		Start:    seg.Start,
		Duration: seg.fmp4.Duration,
		Moof:     seg.fmp4.MoofCount,
		CodecID:  seg.fmp4.codecID,
		Ready:    true,
	}
	_ = pe.persist.writeOp(dvrJournalOp{Op: dvrOpUpsert, Seg: rec})
	day = dvrDayDate(seg.Start)
	common := pe.commonFor(fpath)
	// First Ready persist only: bump incremental caches. writeMeta just flushes them.
	if !seg.countedInMeta {
		seg.countedInMeta = true
		pe.appendDiskRange(common, seg.Start, trustedSegDuration(seg.fmp4.Duration, 0, pe.segmentDuration))
		pe.setDayNSeg(day, pe.dayNSeg(day)+1)
		pe.setDiskDayNSeg(common, day, pe.diskDayNSeg(common, day)+1)
	}
	ops := pe.persist.journalOps
	if dvrMetaEvery > 0 && ops > 0 && (ops == 1 || ops%dvrMetaEvery == 0) {
		idx.mutex.Unlock()
		idx.writeMeta(pathName)
		idx.mutex.Lock()
	}
}

func (idx *Index) persistDeleteLocked(pe *pathIndex, pathName, fpath, day string) {
	if pe == nil {
		return
	}
	pe.selectLayoutForFpath(fpath)
	common := pe.commonFor(fpath)
	if day == "" {
		day = pe.openDay
	}
	if day == "" {
		day = dvrDayDate(time.Now())
	}
	rel := dvrRelPath(common, fpath)
	op := dvrJournalOp{Op: dvrOpDelete, Seg: dvrSegRec{Rel: rel}}

	// Prefer the live open journal when deleting today's segment on the bound disk.
	if pe.persist != nil && pe.persist.ready && pe.openDay == day &&
		pe.persist.journalPath == pe.layout.dayJournal(day) {
		_ = pe.persist.writeOp(op)
	} else {
		if pe.persist == nil && !pe.complete {
			return
		}
		if pe.layout.common == "" {
			return
		}
		hash := idx.pathHash(pathName, pe)
		if hash == 0 {
			return
		}
		_ = appendJournalOpFile(pe.layout.dayJournal(day), hash, op)
	}
	// Keep the day's RAM list; reclaim reuses it until nseg hits 0.
	idx.dropSegFromDayCacheLocked(pathName, fpath)
}

func (idx *Index) ensurePersistLocked(pathName string, pe *pathIndex) {
	day := pe.openDay
	if day == "" {
		day = dvrDayDate(time.Now())
	}
	idx.bindPersistLocked(pathName, pe, day, "")
}

// ClosePersistResult is returned by ClosePersist.
type ClosePersistResult struct {
	Paths int // paths that had an open persist handle
	Dirty int // paths whose journal had pending ops (fsynced)
}

// ClosePersist fsyncs and closes per-path journals and writes the existing
// .mtx-dvr-meta (ranges / day counts) for paths that recorded since last
// meta flush. Snapshots are not rewritten. Next start replays journals.
func (idx *Index) ClosePersist() ClosePersistResult {
	idx.flushDirtyPacks()
	idx.mutex.Lock()
	type flushJob struct {
		name  string
		dirty bool
	}
	jobs := make([]flushJob, 0, len(idx.paths))
	for name, pe := range idx.paths {
		dirty := pe != nil && pe.persist != nil && pe.persist.journalOps > 0
		jobs = append(jobs, flushJob{name: name, dirty: dirty})
	}
	idx.mutex.Unlock()
	if len(jobs) == 0 {
		return ClosePersistResult{}
	}

	workers := runtime.GOMAXPROCS(0)
	if workers > 8 {
		workers = 8
	}
	if workers > len(jobs) {
		workers = len(jobs)
	}

	var dirtyN atomic.Int32
	var wg sync.WaitGroup
	ch := make(chan flushJob, len(jobs))
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := range ch {
				if j.dirty {
					dirtyN.Add(1)
					idx.writeMeta(j.name)
				}
				idx.mutex.Lock()
				var f *os.File
				needSync := false
				if pe := idx.paths[j.name]; pe != nil && pe.persist != nil {
					f, needSync = pe.persist.takeJournal()
					pe.persist.ready = false
				}
				idx.mutex.Unlock()
				if f != nil {
					if needSync {
						_ = f.Sync()
					}
					_ = f.Close()
				}
			}
		}()
	}
	for _, j := range jobs {
		ch <- j
	}
	close(ch)
	wg.Wait()
	return ClosePersistResult{Paths: len(jobs), Dirty: int(dirtyN.Load())}
}

// Add inserts or updates a segment.
func (idx *Index) Add(pathName, fpath string, start time.Time) {
	if pathName == "" || fpath == "" || start.IsZero() {
		return
	}

	idx.mutex.Lock()
	defer idx.mutex.Unlock()

	pe := idx.ensurePathLocked(pathName)
	idx.addLocked(pe, fpath, start)
}

// AddFromPath decodes start time from fpath using path config and adds the segment.
func (idx *Index) AddFromPath(pathName, fpath string) {
	idx.debug.noteCreate()
	start, ok := idx.decodeStart(pathName, fpath)
	if !ok {
		return
	}
	idx.Add(pathName, fpath, start)
}

// CompleteSegment records a closed segment using duration from the recorder.
// The file is not parsed when codec tracks are already interned for the path.
// parts, when set, are the fMP4 fragments the recorder just wrote; HLS chunks
// are grouped from them so live 1-minute files do not need a second disk read.
func (idx *Index) CompleteSegment(pathName, fpath string, duration time.Duration, parts []recorder.SegmentPart) {
	t0 := time.Now()
	idx.debug.noteComplete()
	defer func() {
		idx.logSlow("CompleteSegment", pathName, time.Since(t0), filepath.Base(fpath))
	}()
	if pathName == "" || fpath == "" {
		return
	}
	start, ok := idx.decodeStart(pathName, fpath)
	if !ok {
		return
	}
	day := dvrDayDate(start)
	idx.mutex.RLock()
	prev := ""
	reinspect := false
	if pe := idx.paths[pathName]; pe != nil {
		if pe.openDay != "" && pe.openDay != day {
			prev = pe.openDay
		}
		reinspect = pe.reinspectNext
	}
	idx.mutex.RUnlock()
	if prev != "" {
		idx.compactOpenDay(pathName)
		idx.writeMeta(pathName)
	}
	idx.Add(pathName, fpath, start)
	idx.bindPersistFile(pathName, day, fpath)
	idx.pinLiveDayIfNeeded(pathName, day)
	if prev != "" {
		idx.evictStalePinned(pathName)
	}

	idx.mutex.RLock()
	pathConfs := idx.pathConfs
	idx.mutex.RUnlock()
	if pathConfs == nil {
		return
	}
	pathConf, _, err := conf.FindPathConf(pathConfs, pathName)
	if err != nil {
		return
	}

	nominal := time.Duration(pathConf.RecordSegmentDuration)
	part := time.Duration(pathConf.RecordPartDuration)
	if duration <= 0 {
		duration = nominal
	}
	if duration <= 0 {
		return
	}

	// Duration/Ready must be set for both formats: day snapshots skip !Ready
	// segments, so MPEG-TS archive playlists would otherwise go empty after
	// compact/reload even though .ts files exist on disk.
	meta := fmp4SegMeta{
		Duration: duration,
		Ready:    true,
	}
	var tracks []*fmp4.InitTrack
	if pathConf.RecordFormat == conf.RecordFormatFMP4 {
		meta.MoofCount = estimateMoofCount(duration, part, nominal)
		tracks = idx.internedTracksOf(pathName)
		if len(tracks) == 0 || reinspect {
			if reinspect {
				idx.mutex.Lock()
				if pe := idx.paths[pathName]; pe != nil {
					pe.reinspectNext = false
				}
				idx.mutex.Unlock()
			}
			tIns := time.Now()
			ins, tr, ierr := inspectFMP4Segment(fpath)
			idx.debug.noteInspect(time.Since(tIns))
			if ierr == nil && ins.Ready {
				ins.Duration = duration
				if ins.MoofCount == 0 {
					ins.MoofCount = meta.MoofCount
				}
				meta = ins
				tracks = tr
			}
		}
		chunkDur := time.Duration(pathConf.RecordHlsChunkDuration)
		if n := applyRecorderParts(&meta, parts, chunkDur); n == 0 && shouldSliceFMP4(duration, chunkDur) {
			idx.enqueueChunkJob(pathName, fpath)
		}
	}
	idx.SetFMP4Meta(pathName, fpath, meta, tracks)
	idx.PersistUpsert(pathName, fpath)
	if len(meta.Chunks) > 1 {
		idx.markPackDirty(pathName, dvrDayDate(start))
	}
}

// Remove deletes a segment by absolute file path.
func (idx *Index) Remove(fpath string) {
	t0 := time.Now()
	idx.debug.noteRemove()
	pathNameOut := ""
	defer func() {
		idx.logSlow("Remove", pathNameOut, time.Since(t0), filepath.Base(fpath))
	}()
	if fpath == "" {
		return
	}
	pathName := idx.pathNameForFpath(fpath)
	pathNameOut = pathName
	if pathName == "" {
		return
	}
	idx.RemoveIndexed(pathName, fpath)
}

// RemoveIndexed deletes a segment from disk indexes, meta, and RAM ranges.
// Works for cold days that are not pinned in pe.segments.
func (idx *Index) RemoveIndexed(pathName, fpath string) {
	if idx == nil || pathName == "" || fpath == "" {
		return
	}
	clean := filepath.Clean(fpath)
	name := filepath.Base(fpath)

	idx.mutex.Lock()
	pe := idx.paths[pathName]
	if pe == nil {
		idx.mutex.Unlock()
		return
	}
	idx.fillLayoutsLocked(pe, pathName)
	pe.selectLayoutForFpath(fpath)
	common := pe.commonFor(fpath)
	layout := pe.layout
	if layout.common == "" {
		if l := layoutForFpath(pe.allLayouts(), fpath); l.common != "" {
			layout = l
			common = l.common
		}
	}

	start := time.Time{}
	dur := pe.segmentDuration
	removedLive := false

	if seg, ok := pe.byName[name]; ok {
		if seg.Fpath() == fpath || filepath.Clean(seg.Fpath()) == clean || seg.Name() == name {
			start = seg.Start
			if seg.fmp4.Duration > 0 {
				dur = seg.fmp4.Duration
			}
			removedLive = true
			delete(pe.byName, name)
			for i, s := range pe.segments {
				if s == seg {
					pe.segments = append(pe.segments[:i], pe.segments[i+1:]...)
					break
				}
			}
		}
	}

	if cachedStart, cachedDur, cachedOK := idx.dropSegFromDayCacheLocked(pathName, fpath); cachedOK {
		if start.IsZero() {
			start = cachedStart
		}
		if cachedDur > 0 {
			dur = cachedDur
		}
		removedLive = true
	}

	idx.mutex.Unlock()

	if start.IsZero() {
		if t, ok := idx.decodeStart(pathName, fpath); ok {
			start = t
		}
	}
	day := dvrDayDate(start)
	if day == "" {
		day = dvrDayDate(time.Now())
	}
	if dur <= 0 {
		dur = time.Second
	}
	cutoff := time.Time{}
	if !start.IsZero() {
		cutoff = start.Add(dur)
	}

	idx.mutex.Lock()
	pe = idx.paths[pathName]
	if pe == nil {
		idx.mutex.Unlock()
		return
	}
	if common == "" {
		common = pe.commonFor(fpath)
	}
	if layout.common == "" {
		pe.selectLayoutForFpath(fpath)
		layout = pe.layout
	}

	idx.persistDeleteLocked(pe, pathName, fpath, day)

	nominal := pe.segmentDuration
	oldest := !start.IsZero() && idx.segmentIsOldestLocked(pe, pathName, fpath, start)
	next := idx.nextSegmentStartLocked(pe, pathName, fpath, start)

	inMeta := pe.dayNSeg(day) > 0 || pe.diskDayNSeg(common, day) > 0
	if removedLive || inMeta {
		pe.setDayNSeg(day, pe.dayNSeg(day)-1)
		pe.setDiskDayNSeg(common, day, pe.diskDayNSeg(common, day)-1)
	}
	if !start.IsZero() {
		segEnd := cutoff
		if !next.IsZero() && next.After(start) && next.Before(segEnd) {
			segEnd = next
		}
		pe.dropCoverageLocked(common, start, segEnd, oldest, next, nominal)
	} else if removedLive {
		pe.rangesOK = false
	}

	forgetFMP4FileCaches(fpath)
	forgetFMP4FileCaches(clean)
	if pe.dayNSeg(day) == 0 {
		idx.dropDayCacheKeyLocked(pathName, day)
	}
	if inMeta && pe.dayNSeg(day) == 0 {
		idx.unpinDayLocked(pe, day)
	}

	dayEmptyOnDisk := common != "" && inMeta && pe.diskDayNSeg(common, day) == 0
	dayGone := inMeta && pe.dayNSeg(day) == 0
	complete := pe.complete
	if idx.metaDirty == nil {
		idx.metaDirty = make(map[string]int)
	}
	idx.metaDirty[pathName]++
	dirtyN := idx.metaDirty[pathName]
	idx.mutex.Unlock()

	idx.dropDirCacheName(filepath.Dir(fpath), name)
	if complete && dayEmptyOnDisk {
		unlinkLayoutDay(layout, day)
		if layout.dateDir {
			idx.dropDirCache(filepath.Join(layout.common, day))
		}
	}
	if complete && (dayGone || dirtyN >= dvrMetaEvery || dayEmptyOnDisk) {
		idx.writeMeta(pathName)
		idx.mutex.Lock()
		if idx.metaDirty != nil {
			delete(idx.metaDirty, pathName)
		}
		idx.mutex.Unlock()
	}
}

func (idx *Index) pathNameForFpath(fpath string) string {
	if idx == nil || fpath == "" {
		return ""
	}
	name := filepath.Base(fpath)
	clean := filepath.Clean(fpath)

	idx.mutex.RLock()
	defer idx.mutex.RUnlock()
	best := ""
	bestLen := -1
	for pathName, pe := range idx.paths {
		if pe == nil {
			continue
		}
		if seg, ok := pe.byName[name]; ok {
			if seg.Fpath() == fpath || filepath.Clean(seg.Fpath()) == clean {
				return pathName
			}
		}
		for _, l := range pe.allLayouts() {
			if l.common == "" {
				continue
			}
			if !cleanPathUnderRoot(fpath, l.common) && !cleanPathUnderRoot(clean, l.common) {
				continue
			}
			n := len(l.common)
			if n > bestLen {
				best = pathName
				bestLen = n
			}
		}
	}
	return best
}

// Ranges returns cached recording ranges for a path.
func (idx *Index) Ranges(pathName string) []RecordingRange {
	idx.mutex.RLock()
	pe := idx.paths[pathName]
	if pe == nil {
		idx.mutex.RUnlock()
		return []RecordingRange{}
	}
	// Hot path: complete index already has incremental pe.ranges.
	if pe.complete && pe.rangesOK {
		out := idx.rangesSnapshotLocked(pe)
		idx.mutex.RUnlock()
		return out
	}
	if !pe.complete && len(pe.segments) == 0 {
		idx.mutex.RUnlock()
		return []RecordingRange{}
	}
	needBuild := !pe.complete && !pe.rangesOK && len(pe.segments) > 0
	idx.mutex.RUnlock()
	if needBuild {
		idx.mutex.Lock()
		pe = idx.paths[pathName]
		if pe != nil && !pe.complete && !pe.rangesOK && len(pe.segments) > 0 {
			pe.ranges = buildRanges(pe.timedSegsLocked(time.Now()), pe.segmentDuration, time.Now())
			pe.rangesOK = true
		}
		if pe == nil {
			idx.mutex.Unlock()
			return []RecordingRange{}
		}
		out := idx.rangesSnapshotLocked(pe)
		idx.mutex.Unlock()
		return out
	}

	idx.mutex.RLock()
	pe = idx.paths[pathName]
	if pe == nil {
		idx.mutex.RUnlock()
		return []RecordingRange{}
	}
	out := idx.rangesSnapshotLocked(pe)
	idx.mutex.RUnlock()
	return out
}

func (idx *Index) rangesSnapshotLocked(pe *pathIndex) []RecordingRange {
	if pe == nil || len(pe.ranges) == 0 {
		return []RecordingRange{}
	}
	out := make([]RecordingRange, len(pe.ranges))
	copy(out, pe.ranges)

	if n := len(pe.segments); n > 0 && !pe.segments[n-1].fmp4.Ready {
		last := pe.segments[n-1]
		maxAge := pe.segmentDuration + rangeMergeTolerance(pe.segmentDuration)
		if maxAge < time.Second {
			maxAge = time.Second
		}
		if time.Since(last.Start) <= maxAge {
			lastStart := last.Start.Unix()
			nowUnix := time.Now().Unix()
			if nowUnix > lastStart {
				if len(out) == 0 {
					out = []RecordingRange{{From: lastStart, Duration: nowUnix - lastStart}}
				} else if out[len(out)-1].From <= lastStart {
					out[len(out)-1].Duration = nowUnix - out[len(out)-1].From
				}
			}
		}
	}
	return out
}

func (pe *pathIndex) timedSegsLocked(now time.Time) []timedSeg {
	out := make([]timedSeg, len(pe.segments))
	for i, s := range pe.segments {
		var nextDelta time.Duration
		if i+1 < len(pe.segments) {
			nextDelta = pe.segments[i+1].Start.Sub(s.Start)
		}
		stored := time.Duration(0)
		if s.fmp4.Ready {
			stored = s.fmp4.Duration
		}
		dur := trustedSegDuration(stored, nextDelta, pe.segmentDuration)
		if i+1 >= len(pe.segments) && stored <= 0 {
			if age := now.Sub(s.Start); age > 0 && age < pe.segmentDuration {
				dur = age
			}
		}
		out[i] = timedSeg{Start: s.Start, Duration: dur}
	}
	return out
}

// SegmentsInWindow returns segments that overlap [start, start+duration].
// A segment that started before `start` is included if it still covers that instant
// (otherwise archive-{from}-* skips the current file and the player jumps forward).
func (idx *Index) SegmentsInWindow(pathName string, start time.Time, duration time.Duration) []*IndexedSegment {
	if duration > maxArchiveDuration {
		duration = maxArchiveDuration
	}
	if duration <= 0 {
		return nil
	}
	end := start.Add(duration)

	idx.mutex.RLock()
	pe := idx.paths[pathName]
	if pe == nil {
		idx.mutex.RUnlock()
		return nil
	}
	days := daysForWindow(pe.days, start, end)
	dayNames := make([]string, len(pe.days))
	for i, d := range pe.days {
		dayNames[i] = d.Date
	}
	liveOnly := len(days) == 0 && len(pe.segments) > 0
	nominal := pe.segmentDuration
	idx.mutex.RUnlock()
	if nominal <= 0 {
		nominal = time.Hour
	}

	collect := func(segs []*IndexedSegment) []*IndexedSegment {
		var out []*IndexedSegment
		for _, s := range segs {
			if s.Start.After(end) {
				continue
			}
			inWindow := !s.Start.Before(start) && !s.Start.After(end)
			if inWindow || segmentOverlaps(s, start, end, nominal) {
				cp := *s
				out = append(out, &cp)
			}
		}
		return out
	}

	if liveOnly {
		idx.mutex.RLock()
		defer idx.mutex.RUnlock()
		pe = idx.paths[pathName]
		if pe == nil {
			return nil
		}
		return collect(pe.segments)
	}

	var out []*IndexedSegment
	for _, day := range days {
		out = append(out, collect(idx.segsForDay(pathName, day))...)
	}
	// A file is stored under the day it started, so the one that runs through
	// local midnight lives in yesterday's folder. daysForWindow drops that day
	// when the window starts at 00:00. Keep only that one file; chunk trim
	// then leaves the single chunk that covers midnight.
	if spill := midnightSpillDay(start, end, nominal, dayNames); spill != "" && !dayListed(days, spill) {
		out = appendSpillSegment(out, lastOverlappingSegment(idx.segsForDay(pathName, spill), start, end, nominal))
	}
	// Days listed in meta but not yet pinned/cached (or only RAM live segs):
	// fall back to in-memory segments so playlist never goes empty while recording.
	if len(out) == 0 {
		idx.mutex.RLock()
		defer idx.mutex.RUnlock()
		pe = idx.paths[pathName]
		if pe == nil {
			return nil
		}
		return collect(pe.segments)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Start.Before(out[j].Start) })
	return out
}

// midnightSpillDay is yesterday when the window starts in the first segment
// after local midnight. A file that long can still be playing, and it is
// filed under the day it started. Empty when yesterday is not indexed or the
// window begins earlier (that day is already selected) or later.
func midnightSpillDay(start, end time.Time, nominal time.Duration, days []string) string {
	if nominal <= 0 || len(days) == 0 || !end.After(start) {
		return ""
	}
	local := start.In(time.Local)
	midnight := time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, time.Local)
	if start.Before(midnight) || !start.Before(midnight.Add(nominal)) {
		return ""
	}
	prev := midnight.AddDate(0, 0, -1).Format("2006-01-02")
	if !dayListed(days, prev) {
		return ""
	}
	return prev
}

func dayListed(days []string, day string) bool {
	for _, d := range days {
		if d == day {
			return true
		}
	}
	return false
}

func lastOverlappingSegment(segs []*IndexedSegment, start, end time.Time, nominal time.Duration) *IndexedSegment {
	var tail *IndexedSegment
	for _, s := range segs {
		if s.Start.After(end) {
			break
		}
		if !segmentOverlaps(s, start, end, nominal) {
			continue
		}
		cp := *s
		tail = &cp
	}
	return tail
}

func appendSpillSegment(out []*IndexedSegment, tail *IndexedSegment) []*IndexedSegment {
	if tail == nil {
		return out
	}
	name := tail.Name()
	if name != "" {
		for _, s := range out {
			if s.Name() == name {
				return out
			}
		}
	}
	return append(out, tail)
}

func segmentOverlaps(s *IndexedSegment, start, end time.Time, nominal time.Duration) bool {
	dur := nominal
	if s.fmp4.Ready && s.fmp4.Duration > 0 {
		dur = s.fmp4.Duration
	}
	if dur <= 0 {
		return false
	}
	segEnd := s.Start.Add(dur)
	return s.Start.Before(end) && segEnd.After(start)
}

// FindNearest returns the segment that best matches timestamp t:
// the last segment with Start <= t, or the first segment after t if none.
func dayFromFileName(name string) (string, bool) {
	if len(name) >= 10 && name[4] == '-' && name[7] == '-' {
		day := name[:10]
		if isDayDirName(day) {
			return day, true
		}
	}
	return "", false
}

func (idx *Index) FindNearest(pathName string, t time.Time) (*IndexedSegment, bool) {
	day := dvrDayDate(t)
	segs := idx.segsForDay(pathName, day)
	if len(segs) == 0 {
		idx.mutex.RLock()
		pe := idx.paths[pathName]
		prev := ""
		if pe != nil {
			for _, d := range pe.days {
				if d.Date >= day {
					break
				}
				prev = d.Date
			}
			if len(segs) == 0 && len(pe.days) == 0 && len(pe.segments) > 0 {
				copied := make([]*IndexedSegment, len(pe.segments))
				for i, s := range pe.segments {
					cp := *s
					copied[i] = &cp
				}
				idx.mutex.RUnlock()
				segs = copied
			} else {
				idx.mutex.RUnlock()
			}
		} else {
			idx.mutex.RUnlock()
		}
		if prev != "" && len(segs) == 0 {
			segs = idx.segsForDay(pathName, prev)
		}
	}
	if len(segs) == 0 {
		return nil, false
	}
	i := sort.Search(len(segs), func(i int) bool {
		return segs[i].Start.After(t)
	})
	if i == 0 {
		seg := *segs[0]
		return &seg, true
	}
	seg := *segs[i-1]
	return &seg, true
}

// LatestFMP4Tracks returns init tracks from the newest fMP4 segment.
func (idx *Index) LatestFMP4Tracks(pathName string) []*fmp4.InitTrack {
	idx.mutex.RLock()
	pe := idx.paths[pathName]
	var fpath string
	if pe != nil {
		for i := len(pe.segments) - 1; i >= 0; i-- {
			seg := pe.segments[i]
			if tr := seg.tracks(); len(tr) > 0 {
				idx.mutex.RUnlock()
				return tr
			}
			if p := seg.Fpath(); p != "" {
				fpath = p
				break
			}
		}
	}
	idx.mutex.RUnlock()
	if fpath == "" {
		return nil
	}

	tracks := loadFMP4Tracks(fpath)
	if len(tracks) == 0 {
		return nil
	}

	idx.mutex.Lock()
	if pe := idx.paths[pathName]; pe != nil {
		tracks = internTracks(pe, tracks)
		if seg, ok := pe.byName[filepath.Base(fpath)]; ok {
			seg.fmp4.codecID = internCodecID(pe, tracks)
			seg.codecs = &pe.internedTracks
		}
	}
	idx.mutex.Unlock()
	return tracks
}

// FindLatest returns the most recent segment for a path.
func (idx *Index) FindLatest(pathName string) (*IndexedSegment, bool) {
	idx.mutex.RLock()
	pe := idx.paths[pathName]
	if pe == nil {
		idx.mutex.RUnlock()
		return nil, false
	}
	if n := len(pe.segments); n > 0 {
		seg := *pe.segments[n-1]
		idx.mutex.RUnlock()
		return &seg, true
	}
	last := pe.lastDay()
	idx.mutex.RUnlock()
	if last == "" {
		return nil, false
	}
	segs := idx.segsForDay(pathName, last)
	if len(segs) == 0 {
		return nil, false
	}
	seg := *segs[len(segs)-1]
	return &seg, true
}

// FindByName returns the absolute path of a segment basename, if present.
func (idx *Index) FindByName(pathName, fileName string) (string, bool) {
	idx.mutex.RLock()
	pe := idx.paths[pathName]
	if pe != nil {
		if seg, ok := pe.byName[fileName]; ok {
			fpath := seg.Fpath()
			idx.mutex.RUnlock()
			return fpath, true
		}
	}
	idx.mutex.RUnlock()
	day, ok := dayFromFileName(fileName)
	if !ok {
		return "", false
	}
	for _, s := range idx.segsForDay(pathName, day) {
		if s.Name() == fileName {
			return s.Fpath(), true
		}
	}
	return "", false
}

func (idx *Index) ensurePathLocked(pathName string) *pathIndex {
	pe := idx.paths[pathName]
	if pe != nil {
		idx.fillLayoutsLocked(pe, pathName)
		return pe
	}
	dur := time.Hour
	if idx.pathConfs != nil {
		if pathConf, _, err := conf.FindPathConf(idx.pathConfs, pathName); err == nil {
			dur = time.Duration(pathConf.RecordSegmentDuration)
		}
	}
	pe = &pathIndex{
		byName:          make(map[string]*IndexedSegment),
		pinnedDays:      make(map[string]struct{}),
		segmentDuration: dur,
	}
	idx.paths[pathName] = pe
	idx.fillLayoutsLocked(pe, pathName)
	return pe
}

func (idx *Index) decodeStart(pathName, fpath string) (time.Time, bool) {
	idx.mutex.RLock()
	pathConfs := idx.pathConfs
	idx.mutex.RUnlock()

	if pathConfs == nil {
		return time.Time{}, false
	}
	pathConf, _, err := conf.FindPathConf(pathConfs, pathName)
	if err != nil {
		return time.Time{}, false
	}

	fpathAbs, _ := filepath.Abs(fpath)
	for _, raw := range pathConf.RecordPathFormats() {
		recordPath := recordstore.PathAddExtension(
			strings.ReplaceAll(raw, "%path", pathName),
			pathConf.RecordFormat,
		)
		recordPath, _ = filepath.Abs(recordPath)
		var pa recordstore.Path
		if pa.Decode(recordPath, fpathAbs) {
			return pa.Start, true
		}
	}
	return time.Time{}, false
}
