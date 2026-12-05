package importer

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/hirochachacha/go-smb2"

	"player-stats-backend-go/internal/storage"
)

const verificationDirectory = "account-verification"

var verificationCode = regexp.MustCompile("^[0-9a-f]{32}$")

type EventCoverage struct {
	MissingDates []string `json:"missingDates"`
	FailedFiles  int      `json:"failedFiles"`
}

// CheckOwnershipProof only reads the dedicated game-command output directory.
// Normal CSV rows and chat messages cannot satisfy a challenge.
func (s *Service) CheckOwnershipProof(ctx context.Context, server, player, code string) (bool, error) {
	if !verificationCode.MatchString(code) {
		return false, nil
	}
	source, ok := s.sourceByID(ctx, server)
	if !ok {
		return false, nil
	}
	name := code + ".json"
	localPath := filepath.Join(source.Directory, verificationDirectory, name)
	file, err := openRegularFile(localPath)
	if err == nil {
		defer file.Close()
		if matchesOwnershipProof(file, player) {
			return true, nil
		}
	}
	settings, err := s.sourceSyncSettings(ctx, source)
	if err != nil {
		return false, err
	}
	verified := false
	err = s.withSMBShare(ctx, func(share *smb2.Share) error {
		remote, err := share.Open(joinSMBPath(joinSMBPath(settings.directory, verificationDirectory), name))
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		defer remote.Close()
		verified = matchesOwnershipProof(remote, player)
		return nil
	})
	return verified, err
}

func matchesOwnershipProof(reader io.Reader, player string) bool {
	var proof struct{ Player string }
	bytes, err := io.ReadAll(io.LimitReader(reader, 1025))
	return err == nil && len(bytes) <= 1024 && json.Unmarshal(bytes, &proof) == nil &&
		proof.Player != "" && storage.Fold(proof.Player) == storage.Fold(player)
}

func openRegularFile(path string) (*os.File, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("日志不是普通文件")
	}
	opened, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	openedInfo, err := opened.Stat()
	if err != nil || !os.SameFile(info, openedInfo) {
		opened.Close()
		return nil, errors.New("读取时日志文件已替换")
	}
	return opened, nil
}

// VisitPersonalEvents scans one player's records without collecting them in
// memory. The caller receives archive coverage separately from match counts.
func (s *Service) VisitPersonalEvents(ctx context.Context, server, player string, from, to time.Time,
	visit func(LogQueryRow) error,
) (EventCoverage, error) {
	result := EventCoverage{MissingDates: []string{}}
	source, ok := s.sourceByID(ctx, server)
	if !ok {
		return result, errors.New("此服务器的日志源不可用")
	}
	files, err := s.localFiles(source)
	if err != nil {
		return result, err
	}
	today := dateOnly(time.Now().In(s.cfg.Location), s.cfg.Location)
	if !today.Before(from) && !today.After(to) {
		snapshot, err := s.acquireActivitySnapshot(ctx, source, storage.Date(today))
		if err != nil {
			if ctx.Err() != nil {
				return result, ctx.Err()
			}
			result.FailedFiles++
		} else {
			defer snapshot.Release()
			if snapshot.entry.day == storage.Date(today) {
				historical := files[:0]
				for _, file := range files {
					day := extractLogDate(file.FileName, s.cfg.Location)
					if day == nil || !day.Equal(today) {
						historical = append(historical, file)
					}
				}
				files = append(historical, snapshot.Files...)
			}
		}
	}
	byDate := make(map[string][]RemoteLogFile)
	for _, file := range files {
		date := extractLogDate(file.FileName, s.cfg.Location)
		if date != nil && !date.Before(from) && !date.After(to) &&
			(!date.Equal(today) || isLiveLogSnapshotName(filepath.Base(file.Path))) {
			day := storage.Date(*date)
			byDate[day] = append(byDate[day], file)
		}
	}
	for date := from; !date.After(to); date = date.AddDate(0, 0, 1) {
		day := storage.Date(date)
		dayFiles := byDate[day]
		sort.Slice(dayFiles, func(i, j int) bool { return dayFiles[i].FileName < dayFiles[j].FileName })
		if len(dayFiles) == 0 {
			result.MissingDates = append(result.MissingDates, day)
		}
		for _, file := range dayFiles {
			readErr, visitErr := scanPersonalEvents(ctx, file, day, player, visit)
			if visitErr != nil {
				return result, visitErr
			}
			if readErr != nil {
				result.FailedFiles++
			}
		}
	}
	return result, ctx.Err()
}

func scanPersonalEvents(ctx context.Context, file RemoteLogFile, day, player string, visit func(LogQueryRow) error) (error, error) {
	opened, err := openRegularFile(file.Path)
	if err != nil {
		return err, nil
	}
	defer opened.Close()
	scanner := bufio.NewScanner(io.LimitReader(opened, file.Size))
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	key := storage.Fold(player)
	var line int64
	for scanner.Scan() {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		line++
		values := splitPrefix(scanner.Text())
		if len(values) < 4 || strings.TrimSpace(stripBOM(values[0])) != day ||
			storage.Fold(playerName(values)) != key {
			continue
		}
		row := logQueryRow(file, line, values)
		if err := visit(row); err != nil {
			return nil, err
		}
	}
	return scanner.Err(), nil
}
