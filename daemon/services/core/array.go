package core

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"unbalance/daemon/domain"
	"unbalance/daemon/lib"
	"unbalance/daemon/logger"

	"gopkg.in/ini.v1"
)

func (c *Core) sanityCheck() error {
	locations := []string{"/var/local/emhttp"}

	location := lib.SearchFile("var.ini", locations)
	if location == "" {
		return fmt.Errorf("unable to find var.ini (%s)", strings.Join(locations, ", "))
	}

	location = lib.SearchFile("disks.ini", locations)
	if location == "" {
		return fmt.Errorf("unable to find var.ini (%s)", strings.Join(locations, ", "))
	}

	return nil
}

func (c *Core) getCertificate() string {
	// get ssl settings
	ident, err := ini.Load("/boot/config/ident.cfg")
	if err != nil {
		return ""
	}

	usessl := ident.Section("").Key("USE_SSL").String()

	// get array status
	file, err := ini.Load("/var/local/emhttp/var.ini")
	if err != nil {
		return ""
	}

	name := file.Section("").Key("NAME").String()

	cert := getCertificateName(certDir, name)
	logger.LightBlue("cert: %s", cert)

	secure := cert != "" && !(usessl == "" || usessl == "no")

	if secure {
		return cert
	}

	return ""
}

func (c *Core) getStatus() (*domain.Unraid, error) {
	return getArrayData()
}

// autoGatherStrictRefreshHook replaces getArrayData in tests (strict Auto
// Gather refreshes only; manual Gather/Scatter keep refreshUnraid).
var autoGatherStrictRefreshHook func(c *Core) (*domain.Unraid, error)

// refreshUnraidStrict reads fresh array state and never falls back to the
// previously cached state. Auto Gather real-execution paths use it so that a
// read failure cannot hide parity activity, disk problems, or free-space changes.
func (c *Core) refreshUnraidStrict() (*domain.Unraid, error) {
	if autoGatherStrictRefreshHook != nil {
		return autoGatherStrictRefreshHook(c)
	}
	return getArrayData()
}

func (c *Core) refreshUnraid() *domain.Unraid {
	unraid := c.state.Unraid

	newunraid, err := getArrayData()
	if err != nil {
		logger.Yellow("Unable to get storage: %s", err)
		return unraid
	}

	return newunraid
}

func getArrayData() (*domain.Unraid, error) {
	unraid := &domain.Unraid{}

	// get array status
	file, err := ini.Load("/var/local/emhttp/var.ini")
	if err != nil {
		return nil, fmt.Errorf("unable to load var.ini: %w", err)
	}

	numDisks := file.Section("").Key("mdNumDisks").String()
	unraid.NumDisks, _ = strconv.ParseUint(numDisks, 10, 64)

	numProtected := file.Section("").Key("mdNumProtected").String()
	unraid.NumProtected, _ = strconv.ParseUint(numProtected, 10, 64)

	synced := file.Section("").Key("sbSynced").String()
	ut, _ := strconv.ParseUint(synced, 10, 64)
	unraid.Synced = time.Unix(int64(ut), 0)

	syncErrs := file.Section("").Key("sbSyncErrs").String()
	unraid.SyncErrs, _ = strconv.ParseUint(syncErrs, 10, 64)

	unraid.Resync, unraid.ResyncPos, unraid.ResyncKnown = resyncStateFromIni(file)

	mdState := file.Section("").Key("mdState").String()
	unraid.State = mdState

	// get disks
	file, err = ini.Load("/var/local/emhttp/disks.ini")
	if err != nil {
		return nil, fmt.Errorf("unable to load disks.ini: %w", err)
	}

	// get free/size data
	free := make(map[string]uint64)
	size := make(map[string]uint64)
	mounts := make(map[string]bool)

	// err = lib.Shell("df --block-size=1 /mnt/*", mlog.Warning, "Refresh error:", "", func(line string) {
	// 	data := strings.Fields(line)
	// 	size[data[5]], _ = strconv.ParseUint(data[1], 10, 64)
	// 	free[data[5]], _ = strconv.ParseUint(data[3], 10, 64)
	// })

	err = lib.Shell("df --block-size=1 /mnt/*", "", func(line string) {
		data := strings.Fields(line)
		size[data[5]], _ = strconv.ParseUint(data[1], 10, 64)
		free[data[5]], _ = strconv.ParseUint(data[3], 10, 64)
		mounts[data[5]] = true
	})
	if err != nil {
		return nil, fmt.Errorf("unable to get free/size data: %w", err)
	}

	var blockSize, totalSize, totalFree uint64
	var hasBlockSize bool
	disks := make([]*domain.Disk, 0)

	pools := make(map[string]bool)

	// identify cache pools among disks
	for _, section := range file.Sections() {
		// DEFAULT section
		if section.Key("name").String() == "" {
			continue
		}

		diskType := section.Key("type").String()
		diskName := section.Key("name").String()
		diskStatus := section.Key("status").String()

		if !(diskType == "Cache") {
			continue
		}

		if diskStatus == "DISK_NP" {
			continue
		}

		if _, ok := mounts["/mnt/"+diskName]; !ok {
			continue
		}

		pools[diskName] = true
	}

	for _, section := range file.Sections() {
		// DEFAULT section
		if section.Key("name").String() == "" {
			continue
		}

		diskType := section.Key("type").String()
		diskName := section.Key("name").String()
		diskStatus := section.Key("status").String()

		if diskType == "Parity" || diskType == "Flash" || (diskType == "Cache" && !pools[diskName]) || diskStatus == "DISK_NP" {
			continue
		}

		disk := &domain.Disk{}

		disk.ID, _ = strconv.ParseUint(section.Key("idx").String(), 10, 64) // 1
		disk.Name = diskName                                                // disk1, cache
		disk.Path = "/mnt/" + disk.Name                                     // /mnt/disk1, /mnt/cache
		disk.Device = section.Key("device").String()                        // sdp
		disk.Type = diskType                                                // Flash, Parity, Data, Cache
		disk.FsType = section.Key("fsType").String()                        // xfs, reiserfs, btrfs
		disk.Free = free[disk.Path]
		disk.Size = size[disk.Path]
		disk.Serial = section.Key("id").String() // WDC_WD30EZRX-00DC0B0_WD-WMC9T204468
		disk.Status = diskStatus                 // DISK_OK

		var stat syscall.Statfs_t
		e := syscall.Statfs(disk.Path, &stat)
		if e == nil {
			disk.BlocksTotal = stat.Blocks
			disk.BlocksFree = stat.Bavail

			//
			if int64(blockSize) != int64(stat.Bsize) {
				if !hasBlockSize {
					blockSize = uint64(stat.Bsize)
				} else {
					blockSize = 0
				}

				hasBlockSize = true
			}
		}

		totalSize += disk.Size
		totalFree += disk.Free

		disks = append(disks, disk)
	}

	unraid.Size = totalSize
	unraid.Free = totalFree
	unraid.BlockSize = blockSize

	sort.Slice(disks, func(i, j int) bool { return disks[i].ID < disks[j].ID })

	unraid.Disks = disks
	unraid.ArrayDiskIssues = arrayDiskIssuesFromIni(file)

	return unraid, nil
}

// resyncStateFromIni reads mdResync and mdResyncPos from var.ini. known is
// true only when both keys are present and parse as unsigned integers; an
// absent key yields "" which fails to parse, so presence and validity are
// checked together.
func resyncStateFromIni(file *ini.File) (resync, resyncPos uint64, known bool) {
	if file == nil {
		return 0, 0, false
	}
	resync, resyncErr := strconv.ParseUint(strings.TrimSpace(file.Section("").Key("mdResync").String()), 10, 64)
	resyncPos, resyncPosErr := strconv.ParseUint(strings.TrimSpace(file.Section("").Key("mdResyncPos").String()), 10, 64)
	return resync, resyncPos, resyncErr == nil && resyncPosErr == nil
}

// arrayDiskIssuesFromIni returns "<name>: <status>" for every assigned Data or
// Parity disk whose status is not DISK_OK. Only the exact status DISK_NP
// (an empty, unassigned slot) is ignored; DISK_NP_DSBL and every other
// non-OK status (disabled, emulated, invalid, new, wrong) is reported. It
// also reports an issue when no assigned Data disk is found at all.
func arrayDiskIssuesFromIni(file *ini.File) []string {
	issues := make([]string, 0)
	if file == nil {
		return []string{"disks.ini unavailable"}
	}
	assignedData := 0
	for _, section := range file.Sections() {
		name := section.Key("name").String()
		if name == "" {
			continue
		}
		diskType := section.Key("type").String()
		if diskType != "Data" && diskType != "Parity" {
			continue
		}
		status := section.Key("status").String()
		if diskType == "Data" && status != "DISK_NP" {
			assignedData++
		}
		if status == "DISK_OK" || status == "DISK_NP" {
			continue
		}
		if status == "" {
			status = "unknown status"
		}
		issues = append(issues, fmt.Sprintf("%s: %s", name, status))
	}
	sort.Strings(issues)
	// Fail closed if no assigned data disk could be identified (e.g. a
	// changed disks.ini format): health cannot be confirmed.
	if assignedData == 0 {
		issues = append(issues, "no assigned array data disks found in disks.ini; disk health cannot be confirmed")
	}
	return issues
}

func (c *Core) GetTree(path, id string) domain.Branch {
	section := make(map[string]domain.Node)
	order := make([]string, 0)

	elements, _ := os.ReadDir(path)
	for _, element := range elements {
		var node domain.Node

		// default values
		node.ID = c.sid.MustGenerate()
		node.Parent = id
		node.Label = element.Name()

		if element.IsDir() {
			node.Dir = true
			// let's check if the folder is empty
			// we can still get an i/o error, if that's the case
			// we assume the folder's empty
			// otherwise we act accordingly
			empty, err := lib.IsEmpty(filepath.Join(path, element.Name()))
			if err != nil {
				// mlog.Warning("GetTree - Unable to determine if folder is empty: %s", folder)
				node.Leaf = true
			} else {
				node.Leaf = empty
			}
		} else {
			node.Leaf = true
		}

		section[node.ID] = node
		order = append(order, node.ID)
	}

	return domain.Branch{
		Nodes: section,
		Order: order,
	}
}

func (c *Core) Locate(path string) []string {
	logger.Olive("path %s", path)
	locations := make([]string, 0)

	for _, disk := range c.state.Unraid.Disks {
		name := strings.Replace(path, "/mnt/user", "", 1)
		entry := filepath.Join(disk.Path, name)

		logger.Olive("name %s", name)
		logger.Olive("entry %s", entry)

		exists := true
		if _, err := os.Stat(entry); err != nil {
			exists = !os.IsNotExist(err)
		}

		if !exists {
			continue
		}

		locations = append(locations, disk.Name)
	}

	return locations
}

const (
	minLogLines     = 10
	maxLogLines     = 10000
	defaultLogLines = 100
)

func clampLogLines(value int) int {
	if value <= 0 {
		return defaultLogLines
	}
	if value < minLogLines {
		return minLogLines
	}
	if value > maxLogLines {
		return maxLogLines
	}
	return value
}

func (c *Core) GetLog() []string {
	if c.ctx == nil || c.ctx.Paths.LogFile == "" {
		msg := "internal configuration error: log file path is not configured"
		logger.Red("%s", msg)
		return []string{msg}
	}
	logFile := c.ctx.Paths.LogFile
	cmd := fmt.Sprintf("tail -n %d %s", clampLogLines(c.ctx.LogLines), strconv.Quote(logFile))

	log := make([]string, 0)

	err := lib.Shell(cmd, "", func(line string) {
		log = append(log, line)
	})
	if err != nil {
		logger.Yellow("unable to get log: %s", err)
	}

	return log
}

func getCertificateName(certDir, name string) string {
	cert := filepath.Join(certDir, "certificate_bundle.pem")

	exists, err := lib.Exists(cert)
	if err != nil {
		logger.Yellow("unable to check for %s presence:(%s)", cert, err)
		return ""
	}

	if exists {
		return cert
	}

	cert = filepath.Join(certDir, name+"_unraid_bundle.pem")

	exists, err = lib.Exists(cert)
	if err != nil {
		logger.Yellow("unable to check for %s presence:(%s)", cert, err)
		return ""
	}

	if exists {
		return cert
	}

	return ""
}
