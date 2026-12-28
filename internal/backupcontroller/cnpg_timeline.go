// SPDX-License-Identifier: Apache-2.0
package backupcontroller

import (
	"bufio"
	"bytes"
	"compress/bzip2"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	strategyv1alpha1 "github.com/cozystack/cozystack/api/backups/strategy/v1alpha1"
	"github.com/cozystack/cozystack/internal/backupcontroller/cnpgtypes"
)

const (
	// restoreCondRecoveryTimeline says along which timeline a restore to the
	// contents of its backup recovers, and why.
	restoreCondRecoveryTimeline = "RecoveryTimelineSelected"

	walHistorySuffix = ".history"

	// maxTimelineHistorySize bounds what is read of a history file, a line
	// per timeline.
	maxTimelineHistorySize = 1 << 20
)

// cnpgTimelineState says what a restore can do with the timeline of its backup.
type cnpgTimelineState int

const (
	// cnpgTimelineUnknown: the archive did not answer. Worth another look, and
	// never a reason to go on.
	cnpgTimelineUnknown cnpgTimelineState = iota
	cnpgTimelineSelected
	// cnpgTimelineNotChecked: the controller has no way to read this archive.
	cnpgTimelineNotChecked
	// cnpgTimelineLost: no timeline of the archive is known to lead to the
	// backup.
	cnpgTimelineLost
)

func recoveryTimelineCondition(state cnpgTimelineState, message string) metav1.Condition {
	cond := metav1.Condition{Type: restoreCondRecoveryTimeline, Status: metav1.ConditionTrue, Reason: "Selected", Message: message}
	switch state {
	case cnpgTimelineUnknown:
		cond.Status, cond.Reason = metav1.ConditionFalse, "WaitingForArchive"
	case cnpgTimelineLost:
		cond.Status, cond.Reason = metav1.ConditionFalse, "NoTimelineLeadsToBackup"
	case cnpgTimelineNotChecked:
		cond.Status, cond.Reason = metav1.ConditionUnknown, "NotChecked"
	}
	return cond
}

// cnpgRestoreTimeline chooses the targetTLI of a restore that stops at its
// backup.
//
// PostgreSQL recovers along the newest timeline of the archive by default. If
// that one forks off before the backup ends, which happens in an archive that
// a restored cluster wrote to as well, the recovery fails. A number avoids
// that, but PostgreSQL then requires the history file of the timeline, unless
// it is timeline 1, which has none. The file can be missing for good: until
// the first backup attaches the archive to a Cluster, CloudNativePG reports
// every WAL file as archived and drops it, and a restored Cluster writes the
// history of its timeline before that.
//
// Without the file the backup is still good. It is reached by default when the
// archive has no next timeline, or along a newer one that forks off after the
// backup ends. A newer one that is not known to do so is not followed: the
// recovery would fail after the Cluster is deleted.
func (s objectStore) cnpgRestoreTimeline(ctx context.Context, namespace string, store *strategyv1alpha1.BarmanObjectStoreTemplate, serverName string, source *cnpgtypes.Backup) (state cnpgTimelineState, targetTLI, message string) {
	own := cnpgBackupTimeline(source)
	switch own {
	case 0:
		return cnpgTimelineNotChecked, "", "the backup does not record its timeline, so the restore follows the newest one in the archive; no history file confirms that it leads to the backup"
	case 1:
		return cnpgTimelineSelected, "1", "the backup is on timeline 1"
	}

	ctx, cancel := context.WithTimeout(ctx, artifactSizeProbeTimeout)
	defer cancel()

	state, targetTLI, message, err := s.findCNPGTimeline(ctx, namespace, store, serverName, own, source.Status.EndLSN)
	switch {
	case errors.Is(err, errArchiveNotReadable):
		return cnpgTimelineNotChecked, "", fmt.Sprintf("the archive was not checked for the history of timeline %d, so the restore follows the newest one in the archive; no history file confirms that it leads to the backup: %v", own, err)
	case err != nil:
		return cnpgTimelineUnknown, "", fmt.Sprintf("cannot check the timelines of the archive: %v", err)
	}
	return state, targetTLI, message
}

func (s objectStore) findCNPGTimeline(ctx context.Context, namespace string, store *strategyv1alpha1.BarmanObjectStoreTemplate, serverName string, own uint32, endLSN string) (state cnpgTimelineState, targetTLI, message string, err error) {
	bucket, path, err := parseBarmanS3DestinationPath(store.DestinationPath)
	if err != nil {
		return 0, "", "", err
	}
	conn, err := s.cnpgS3Connection(ctx, namespace, store)
	if err != nil {
		return 0, "", "", err
	}
	lister, err := s.lister(conn)
	if err != nil {
		return 0, "", "", err
	}
	// History files lie next to the directories of the WAL files, which a
	// listing that is not recursive skips.
	prefix := serverName + "/wals/"
	if path != "" {
		prefix = path + "/" + prefix
	}
	objects, err := lister.ListObjects(ctx, bucket, prefix, false)
	if err != nil {
		return 0, "", "", err
	}
	histories := map[uint32]string{}
	var newer []uint32
	for _, obj := range objects {
		tli, ok := historyTimeline(strings.TrimPrefix(obj.Key, prefix))
		if !ok {
			continue
		}
		if _, seen := histories[tli]; !seen && tli > own {
			newer = append(newer, tli)
		}
		histories[tli] = obj.Key
	}
	if _, ok := histories[own]; ok {
		return cnpgTimelineSelected, formatTLI(own), fmt.Sprintf("the backup is on timeline %d", own), nil
	}
	// PostgreSQL looks for newer timelines one by one from that of the backup
	// and stops at the first whose history is missing.
	if _, ok := histories[own+1]; !ok {
		return cnpgTimelineSelected, "", fmt.Sprintf("the backup is on timeline %d, and the archive has no next one", own), nil
	}

	end, err := parseLSN(endLSN)
	if err != nil {
		return cnpgTimelineLost, "", fmt.Sprintf("the backup is on timeline %d, whose history is not in the archive, and it does not record where it ends to compare it with the newer timelines there", own), nil
	}
	slices.Sort(newer)
	var unreadable error
	for _, tli := range newer {
		history, err := readTimelineHistory(ctx, lister, bucket, histories[tli])
		if errors.Is(err, errArchiveNotReadable) {
			unreadable = err
			continue
		}
		if err != nil {
			return 0, "", "", err
		}
		if fork, ok := history[own]; ok && fork >= end {
			return cnpgTimelineSelected, formatTLI(tli), fmt.Sprintf(
				"the backup is on timeline %d, whose history is not in the archive; timeline %d continues it after the backup", own, tli), nil
		}
	}
	if unreadable != nil {
		return cnpgTimelineLost, "", fmt.Sprintf("the backup is on timeline %d, whose history is not in the archive, and it is not known whether a newer one there continues it after the backup: %v", own, unreadable), nil
	}
	return cnpgTimelineLost, "", fmt.Sprintf(
		"the backup is on timeline %d, whose history is not in the archive, and none of the newer timelines there continues it after the backup", own), nil
}

func formatTLI(tli uint32) string { return strconv.FormatUint(uint64(tli), 10) }

// historyTimeline returns the timeline whose history file name is, compressed
// or not.
func historyTimeline(name string) (uint32, bool) {
	if len(name) < 8 || !isBarmanWAL(name, name[:8]+walHistorySuffix) {
		return 0, false
	}
	tli, err := strconv.ParseUint(name[:8], 16, 32)
	return uint32(tli), err == nil && tli > 0
}

// readTimelineHistory returns where each ancestor of a timeline was left.
func readTimelineHistory(ctx context.Context, lister s3ObjectLister, bucket, key string) (map[uint32]uint64, error) {
	raw, err := lister.ReadObject(ctx, bucket, key, maxTimelineHistorySize)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", key, err)
	}
	var r io.Reader = bytes.NewReader(raw)
	switch suffix := key[strings.LastIndex(key, walHistorySuffix)+len(walHistorySuffix):]; suffix {
	case "":
	case ".gz":
		if r, err = gzip.NewReader(r); err != nil {
			return nil, fmt.Errorf("read %s: %w", key, err)
		}
	case ".bz2":
		r = bzip2.NewReader(r)
	default:
		return nil, fmt.Errorf("%w: no support for the %s compression of %s", errArchiveNotReadable, suffix, key)
	}

	forks := map[uint32]uint64{}
	lines := bufio.NewScanner(io.LimitReader(r, maxTimelineHistorySize))
	for lines.Scan() {
		// <timeline> <LSN it was left at> <reason>
		fields := strings.Fields(lines.Text())
		if len(fields) == 0 || strings.HasPrefix(fields[0], "#") {
			continue
		}
		if len(fields) < 2 {
			return nil, fmt.Errorf("read %s: malformed line %q", key, lines.Text())
		}
		tli, err := strconv.ParseUint(fields[0], 10, 32)
		if err != nil {
			return nil, fmt.Errorf("read %s: malformed line %q", key, lines.Text())
		}
		if forks[uint32(tli)], err = parseLSN(fields[1]); err != nil {
			return nil, fmt.Errorf("read %s: %w", key, err)
		}
	}
	if err := lines.Err(); err != nil {
		return nil, fmt.Errorf("read %s: %w", key, err)
	}
	return forks, nil
}

// parseLSN reads a WAL position in the form PostgreSQL prints it, 16/B374D848.
func parseLSN(lsn string) (uint64, error) {
	hi, lo, ok := strings.Cut(lsn, "/")
	if ok {
		h, errHi := strconv.ParseUint(hi, 16, 32)
		l, errLo := strconv.ParseUint(lo, 16, 32)
		if errHi == nil && errLo == nil {
			return h<<32 | l, nil
		}
	}
	return 0, fmt.Errorf("%q is not a WAL position", lsn)
}
