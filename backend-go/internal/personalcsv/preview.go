package personalcsv

import (
	"context"
	"sort"
	"time"

	"player-stats-backend-go/internal/importer"
)

const previewLimit = 10

type Event struct {
	Date   string `json:"date"`
	Time   string `json:"time"`
	Action string `json:"action"`
}

type Preview struct {
	From  string  `json:"fromDate"`
	To    string  `json:"toDate"`
	Count int     `json:"count"`
	Rows  []Event `json:"rows"`
	importer.EventCoverage
}

func (s *Service) Search(ctx context.Context, subject Subject, input Range) (Preview, error) {
	from, to, err := s.bounds(input)
	if err != nil {
		return Preview{}, err
	}
	if err := s.require(ctx, subject, input.Server); err != nil {
		return Preview{}, err
	}
	if !s.jobs.acquire() {
		return Preview{}, ErrBusy
	}
	defer s.jobs.release()
	ctx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	result := Preview{From: from.Format(formatDate), To: to.Format(formatDate), Rows: []Event{}}
	recent := make([]Event, 0, previewLimit)
	result.EventCoverage, err = s.source.VisitPersonalEvents(ctx, input.Server, subject.Player, from, to, func(row importer.LogQueryRow) error {
		action := []rune(row.Action)
		if len(action) > 40 {
			action = action[:40]
		}
		event := Event{Date: row.Date, Time: row.Time, Action: string(action)}
		index := sort.Search(len(recent), func(i int) bool {
			return recent[i].Date < event.Date ||
				(recent[i].Date == event.Date && recent[i].Time <= event.Time)
		})
		if index < previewLimit {
			if len(recent) < previewLimit {
				recent = append(recent, Event{})
			}
			copy(recent[index+1:], recent[index:])
			recent[index] = event
		}
		result.Count++
		return nil
	})
	if err != nil {
		return Preview{}, err
	}
	result.Rows = append(result.Rows, recent...)
	return result, nil
}
