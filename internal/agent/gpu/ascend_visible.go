package gpu

import (
	"context"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Rootless containers retain the host's DSMI inventory. Physical device IDs
// can be sparse or remapped (for example by VM passthrough), so ACL must use
// the logical IDs reported by the driver, not a compact container ordinal.
// The result lists them in ascending order, whatever order indexes is in.
func (p *AscendProber) rootlessVisibleDevices(indexes []int) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	info, err := p.info(ctx)
	if err != nil {
		return "", fmt.Errorf("read Ascend physical devices: %w", err)
	}
	physical := map[int][2]int{}
	for _, chip := range parseAscendChips(info) {
		physical[chip.gpu.Index] = [2]int{chip.npu, chip.chip}
	}
	out, err := p.command(ctx, "info", "-m")
	if err != nil {
		return "", fmt.Errorf("read Ascend logical device mapping: %w", err)
	}
	mapping, err := parseAscendLogicalMapping(out)
	if err != nil {
		return "", err
	}
	visible := make([]int, 0, len(indexes))
	seen := map[int]bool{}
	for _, index := range indexes {
		address, ok := physical[index]
		if !ok {
			return "", fmt.Errorf("Ascend physical device %d is absent from the driver inventory", index)
		}
		logical, ok := mapping[address]
		if !ok {
			return "", fmt.Errorf("Ascend physical device %d has no logical device mapping", index)
		}
		if seen[logical] {
			return "", fmt.Errorf("Ascend logical device %d maps to multiple selected devices", logical)
		}
		seen[logical] = true
		visible = append(visible, logical)
	}
	// The ACL runtime refuses a list that is not ascending (EE2002), and the
	// driver's logical IDs need not follow the physical order the cards were
	// selected in. The variable only names the set of dies; the process
	// numbers them 0..N-1 in this order.
	sort.Ints(visible)
	ids := make([]string, len(visible))
	for i, logical := range visible {
		ids[i] = strconv.Itoa(logical)
	}
	return strings.Join(ids, ","), nil
}

var (
	npuMappingHeaderSplitRE = regexp.MustCompile(`\t+|\s{2,}`)
	npuMappingHeaderTokenRE = regexp.MustCompile(`(?i)\b(?:NPU ID|Slot ID|Chip Logic ID|Chip Phy-ID|Chip ID|Chip Name)\b`)
)

func splitNPUMappingHeader(line string) []string {
	cols := npuMappingHeaderSplitRE.Split(strings.TrimSpace(line), -1)
	if len(cols) >= 2 {
		return cols
	}
	return npuMappingHeaderTokenRE.FindAllString(line, -1)
}

func parseAscendLogicalMapping(out string) (map[[2]int]int, error) {
	lines := strings.Split(out, "\n")
	headerLine := -1
	npuIdx, chipIdx, logicIdx, phyIdx, nameIdx := -1, -1, -1, -1, -1
	for i, line := range lines {
		if !strings.Contains(line, "NPU ID") {
			continue
		}
		cols := splitNPUMappingHeader(line)
		nIdx, cIdx, lIdx, pIdx, nmIdx := -1, -1, -1, -1, -1
		for idx, rawCol := range cols {
			col := strings.ToLower(strings.TrimSpace(rawCol))
			switch {
			case col == "npu id":
				nIdx = idx
			case col == "chip id":
				cIdx = idx
			case col == "chip logic id":
				lIdx = idx
			case col == "chip phy-id" || strings.HasPrefix(col, "chip phy-id "):
				pIdx = idx
			case col == "chip name":
				nmIdx = idx
			}
		}
		if nIdx >= 0 && (cIdx >= 0 || lIdx >= 0 || pIdx >= 0 || nmIdx >= 0) {
			headerLine = i
			npuIdx, chipIdx, logicIdx, phyIdx, nameIdx = nIdx, cIdx, lIdx, pIdx, nmIdx
			break
		}
	}
	if headerLine < 0 {
		return nil, fmt.Errorf("Ascend logical device mapping has no recognized header")
	}
	minFields := max(npuIdx, chipIdx, logicIdx, phyIdx) + 1
	result := map[[2]int]int{}
	for _, line := range lines[headerLine+1:] {
		fields := strings.Fields(line)
		if len(fields) < minFields {
			continue
		}
		npu, err := strconv.Atoi(fields[npuIdx])
		if err != nil || npu < 0 {
			continue
		}
		chip := 0
		if chipIdx >= 0 {
			chip, err = strconv.Atoi(fields[chipIdx])
			if err != nil || chip < 0 {
				continue
			}
		}
		var logical int
		if logicIdx >= 0 {
			if fields[logicIdx] == "-" {
				continue
			}
			logical, err = strconv.Atoi(fields[logicIdx])
			if err != nil || logical < 0 {
				continue
			}
		} else {
			// Ascend 950DT omits Chip Logic ID (e.g. "NPU ID  Slot ID  Chip ID
			// Chip Phy-ID  Chip Name"); the logical device ID is the NPU ID.
			if phyIdx >= 0 && fields[phyIdx] == "-" {
				continue
			}
			if nameIdx >= 0 && nameIdx < len(fields) && strings.EqualFold(fields[nameIdx], "mcu") {
				continue
			}
			logical = npu
		}
		key := [2]int{npu, chip}
		if previous, ok := result[key]; ok && previous != logical {
			return nil, fmt.Errorf("Ascend NPU %d chip %d has conflicting logical device mappings", npu, chip)
		}
		result[key] = logical
	}
	return result, nil
}
