package importer

import (
	"bufio"
	"context"
	"errors"
	"os"
	"player-stats-backend-go/internal/catalog"
	"player-stats-backend-go/internal/config"
	"player-stats-backend-go/internal/storage"
	"strings"
	"time"
)

type SnapshotActivity struct {
	Broken int64
	Placed int64
	Latest time.Time
}

type SnapshotResource struct {
	Category string
	Type     string
	Count    int64
}

type snapshotResourceKey struct {
	category string
	typ      string
}

type activitySnapshot struct {
	players   map[string]SnapshotActivity
	resources map[string]map[snapshotResourceKey]int64
	latest    time.Time
}

// TodayActivity reuses the aggregate attached to the source snapshot lease.
func (s *Service) TodayActivity(ctx context.Context, serverID, player, day string) (SnapshotActivity, bool, error) {
	entry, ok, err := s.loadActivityEntry(ctx, serverID, day)
	if err != nil || !ok {
		return SnapshotActivity{}, ok, err
	}
	result := entry.activity.players[storage.Fold(player)]
	result.Latest = entry.activity.latest
	return result, true, nil
}

// TodayResources returns today's live ore/wood/sapling counts from the cached snapshot.
func (s *Service) TodayResources(ctx context.Context, serverID, player, day string) ([]SnapshotResource, bool, error) {
	entry, ok, err := s.loadActivityEntry(ctx, serverID, day)
	if err != nil || !ok {
		return nil, ok, err
	}
	byKey := entry.activity.resources[storage.Fold(player)]
	if len(byKey) == 0 {
		return nil, true, nil
	}
	result := make([]SnapshotResource, 0, len(byKey))
	for k, count := range byKey {
		if count > 0 {
			result = append(result, SnapshotResource{Category: k.category, Type: k.typ, Count: count})
		}
	}
	return result, true, nil
}

func (s *Service) loadActivityEntry(ctx context.Context, serverID, day string) (*liveLogSnapshotEntry, bool, error) {
	source, ok := s.sourceByID(ctx, serverID)
	if !ok {
		return nil, false, nil
	}
	lease, err := s.acquireActivitySnapshot(ctx, source, day)
	if err != nil {
		return nil, false, err
	}
	defer lease.Release()
	if lease.entry.day != day || len(lease.Files) == 0 {
		return nil, false, nil
	}
	entry := lease.entry
	select {
	case <-ctx.Done():
		return nil, false, ctx.Err()
	case entry.activityGate <- struct{}{}:
	}
	defer func() { <-entry.activityGate }()
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	if entry.activity == nil {
		aggregated := &activitySnapshot{
			players:   make(map[string]SnapshotActivity),
			resources: make(map[string]map[snapshotResourceKey]int64),
		}
		p := newParser(s.cfg.Location)
		for _, file := range lease.Files {
			if err := aggregated.scan(ctx, p, file.Path, day); err != nil {
				return nil, false, err
			}
		}
		entry.activity = aggregated
	}
	return entry, true, nil
}

func (s *Service) acquireActivitySnapshot(ctx context.Context, source config.Source, day string) (*liveLogSnapshotLease, error) {
	remote, remoteErr := s.acquireTodayLogSnapshot(ctx, source)
	if remoteErr == nil && remote.entry.day == day && len(remote.Files) > 0 {
		return remote, nil
	}
	if remote != nil {
		remote.Release()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	local, err := s.liveSnapshots.acquire(ctx, "activity-local:"+source.ID, func(refreshCtx context.Context) ([]RemoteLogFile, error) {
		return s.snapshotLocalActivityFiles(refreshCtx, source, storage.Date(time.Now().In(s.cfg.Location)))
	})
	if err != nil {
		return nil, errors.Join(remoteErr, err)
	}
	return local, nil
}

func (s *Service) snapshotLocalActivityFiles(ctx context.Context, source config.Source, day string) ([]RemoteLogFile, error) {
	files, err := s.localFiles(source)
	if err != nil {
		return nil, err
	}
	snapshots := make([]RemoteLogFile, 0)
	for _, file := range files {
		if err := ctx.Err(); err != nil {
			s.liveSnapshots.removeFiles(snapshots)
			return nil, err
		}
		date := extractLogDate(file.FileName, s.cfg.Location)
		if date == nil || storage.Date(*date) != day || file.Size == 0 {
			continue
		}
		info, err := os.Lstat(file.Path)
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		opened, err := os.Open(file.Path)
		if err != nil {
			s.liveSnapshots.removeFiles(snapshots)
			return nil, err
		}
		path, size, err := writeLiveLogSnapshot(opened, file.Size, s.liveSnapshots.root, source.ID)
		opened.Close()
		if err != nil {
			s.liveSnapshots.removeFiles(snapshots)
			return nil, err
		}
		file.Path, file.Size = path, size
		snapshots = append(snapshots, file)
	}
	return snapshots, nil
}

func (a *activitySnapshot) scan(ctx context.Context, p parser, path, day string) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		if err := ctx.Err(); err != nil {
			return err
		}
		columns := splitPrefix(scanner.Text())
		if len(columns) == 0 || strings.TrimSpace(stripBOM(columns[0])) != day {
			continue
		}
		if at, ok := parseDateTime(columns, p.location); ok && at.After(a.latest) {
			a.latest = at
		}
		record, ok := p.parseActionRecord(columns)
		if !ok {
			continue
		}
		key := storage.Fold(record.playerName)
		counts := a.players[key]
		switch record.action {
		case "DESTROY_BLOCK":
			counts.Broken++
			a.collectResource(key, valueAt(columns, 12))
		case "PLACE_BLOCK":
			counts.Placed++
		}
		a.players[key] = counts
	}
	return scanner.Err()
}

func (a *activitySnapshot) collectResource(playerKey, blockID string) {
	if blockID == "" {
		return
	}
	if oreType, ok := catalog.OreTypeFromBlock(blockID); ok {
		a.addResource(playerKey, "ore", oreType)
	}
	if woodType, ok := catalog.WoodTypeFromBlock(blockID); ok {
		a.addResource(playerKey, "wood", woodType)
	}
	if saplingType, ok := catalog.SaplingTypeFromBlock(blockID); ok {
		a.addResource(playerKey, "sapling", saplingType)
	}
}

func (a *activitySnapshot) addResource(playerKey, category, typ string) {
	byKey := a.resources[playerKey]
	if byKey == nil {
		byKey = make(map[snapshotResourceKey]int64)
		a.resources[playerKey] = byKey
	}
	byKey[snapshotResourceKey{category: category, typ: typ}]++
}
