package main

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// wibZone memakai FixedZone agar tidak bergantung pada OS tzdata di container minimal.
var wibZone = time.FixedZone("WIB", 7*3600)

// WorkSchedule mengatur jam masuk/pulang, toleransi keterlambatan, dan default cooldown.
type WorkSchedule struct {
	StartHour        int // misal 8 (08:00)
	StartMinute      int
	EndHour          int // misal 17 (17:00)
	EndMinute        int
	LateToleranceMin int // toleransi keterlambatan (menit), misal 15
	DefaultCooldown  int // default anti-double-tap (detik), misal 60
}

// AttendanceEval menyimpan hasil evaluasi ketepatan waktu absen.
type AttendanceEval struct {
	Punctuality string `json:"punctuality"` // ON_TIME, LATE, EARLY_LEAVE, NORMAL
	DiffMinutes int    `json:"diff_minutes"`
	EvaluatedAt string `json:"evaluated_at"`
}

// ParseHHMM mem-parsing string jam format "HH:MM" menjadi (jam, menit).
func ParseHHMM(hhmm string) (int, int, error) {
	parts := strings.Split(strings.TrimSpace(hhmm), ":")
	if len(parts) != 2 {
		return 0, 0, fmt.Errorf("invalid time format %q (expected HH:MM)", hhmm)
	}
	h, err1 := strconv.Atoi(parts[0])
	m, err2 := strconv.Atoi(parts[1])
	if err1 != nil || err2 != nil || h < 0 || h > 23 || m < 0 || m > 59 {
		return 0, 0, fmt.Errorf("invalid clock value %q", hhmm)
	}
	return h, m, nil
}

// Evaluate menentukan status ketepatan waktu berdasarkan checkType ("CHECK_IN" / "CHECK_OUT").
func (s WorkSchedule) Evaluate(checkType string, now time.Time) AttendanceEval {
	localNow := now.In(wibZone)
	y, m, d := localNow.Date()

	switch strings.ToUpper(strings.TrimSpace(checkType)) {
	case "CHECK_IN":
		deadline := time.Date(y, m, d, s.StartHour, s.StartMinute, 0, 0, wibZone).
			Add(time.Duration(s.LateToleranceMin) * time.Minute)
		diffMin := int(localNow.Sub(deadline).Minutes())
		if diffMin > 0 {
			return AttendanceEval{
				Punctuality: "LATE",
				DiffMinutes: diffMin,
				EvaluatedAt: localNow.Format(time.RFC3339),
			}
		}
		return AttendanceEval{
			Punctuality: "ON_TIME",
			DiffMinutes: 0,
			EvaluatedAt: localNow.Format(time.RFC3339),
		}

	case "CHECK_OUT":
		endTime := time.Date(y, m, d, s.EndHour, s.EndMinute, 0, 0, wibZone)
		diffMin := int(endTime.Sub(localNow).Minutes())
		if diffMin > 0 {
			return AttendanceEval{
				Punctuality: "EARLY_LEAVE",
				DiffMinutes: diffMin,
				EvaluatedAt: localNow.Format(time.RFC3339),
			}
		}
		return AttendanceEval{
			Punctuality: "NORMAL",
			DiffMinutes: 0,
			EvaluatedAt: localNow.Format(time.RFC3339),
		}

	default:
		return AttendanceEval{
			Punctuality: "NORMAL",
			DiffMinutes: 0,
			EvaluatedAt: localNow.Format(time.RFC3339),
		}
	}
}
