package main

import (
	"fmt"
	"math"
	"sort"
	"strings"
	"time"
)

type attendanceLogEntry struct {
	ID              int64
	RequestID       string
	UserID          string
	FullName        string
	Action          string
	Status          string
	SimilarityScore *float64
	DetScore        *float64
	LatencyMS       *float64
	Latitude        *float64
	Longitude       *float64
	DeviceInfo      string
	Punctuality     string
	DiffMinutes     *int
	DistanceMeters  *float64
	CreatedAtRaw    string
	CreatedAt       time.Time
	HasTime         bool
}

type dailyAttendanceRow struct {
	Date         string
	UserID       string
	FullName     string
	CheckInTime  time.Time
	HasCheckIn   bool
	CheckInStat  string
	LateMinutes  int
	CheckOutTime time.Time
	HasCheckOut  bool
	CheckOutStat string
	EarlyMinutes int
	InDistance   *float64
	DeviceInfo   string
}

type employeeSummaryRow struct {
	UserID         string
	FullName       string
	DaysPresent    int
	OnTimeDays     int
	LateDays       int
	TotalLateMin   int
	EarlyLeaveDays int
	TotalWorkHours float64
}

func badgeStyleForStatus(status string) int {
	switch strings.ToUpper(strings.TrimSpace(status)) {
	case "ON_TIME", "NORMAL", "MATCH", "ENROLLED", "SUCCESS", "UPDATED", "CREATED":
		return styleOK
	case "LATE", "EARLY_LEAVE", "COOLDOWN":
		return styleWarn
	case "", "-":
		return styleCenter
	default:
		return styleErr
	}
}

func asString(m map[string]any, key string) string {
	v, ok := m[key]
	if !ok || v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return strings.TrimSpace(s)
	}
	return strings.TrimSpace(fmt.Sprint(v))
}

func asFloatPtr(m map[string]any, key string) *float64 {
	v, ok := m[key]
	if !ok || v == nil {
		return nil
	}
	switch n := v.(type) {
	case float64:
		if math.IsNaN(n) || math.IsInf(n, 0) {
			return nil
		}
		val := n
		return &val
	case int:
		val := float64(n)
		return &val
	case int64:
		val := float64(n)
		return &val
	default:
		return nil
	}
}

func asIntPtr(m map[string]any, key string) *int {
	fp := asFloatPtr(m, key)
	if fp == nil {
		return nil
	}
	val := int(math.Round(*fp))
	return &val
}

func parseLogTimestampWIB(raw string) (time.Time, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}, false
	}
	layouts := []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02T15:04:05.999999-07:00",
		"2006-01-02 15:04:05",
	}
	for _, layout := range layouts {
		if t, err := time.Parse(layout, raw); err == nil {
			return t.In(wibZone), true
		}
	}
	return time.Time{}, false
}

func parseAttendanceLogs(rawLogs []any) []attendanceLogEntry {
	entries := make([]attendanceLogEntry, 0, len(rawLogs))
	for _, item := range rawLogs {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		entry := attendanceLogEntry{
			RequestID:       asString(m, "request_id"),
			UserID:          asString(m, "user_id"),
			FullName:        asString(m, "full_name"),
			Action:          strings.ToUpper(asString(m, "action")),
			Status:          strings.ToUpper(asString(m, "status")),
			SimilarityScore: asFloatPtr(m, "similarity_score"),
			DetScore:        asFloatPtr(m, "det_score"),
			LatencyMS:       asFloatPtr(m, "latency_ms"),
			Latitude:        asFloatPtr(m, "latitude"),
			Longitude:       asFloatPtr(m, "longitude"),
			DeviceInfo:      asString(m, "device_info"),
			CreatedAtRaw:    asString(m, "created_at"),
		}
		if idPtr := asFloatPtr(m, "id"); idPtr != nil {
			entry.ID = int64(*idPtr)
		}
		if meta, ok := m["extra_meta"].(map[string]any); ok {
			entry.Punctuality = strings.ToUpper(asString(meta, "punctuality"))
			entry.DiffMinutes = asIntPtr(meta, "diff_minutes")
			entry.DistanceMeters = asFloatPtr(meta, "distance_meters")
		}
		if t, ok := parseLogTimestampWIB(entry.CreatedAtRaw); ok {
			entry.CreatedAt = t
			entry.HasTime = true
		}
		entries = append(entries, entry)
	}

	// Urutkan kronologis (lama -> baru) untuk agregasi masuk pertama & pulang terakhir
	sort.SliceStable(entries, func(i, j int) bool {
		if entries[i].HasTime && entries[j].HasTime && !entries[i].CreatedAt.Equal(entries[j].CreatedAt) {
			return entries[i].CreatedAt.Before(entries[j].CreatedAt)
		}
		return entries[i].ID < entries[j].ID
	})
	return entries
}

// buildAttendanceReportXLSX menyusun file Excel 3 sheet: Rekap Harian, Ringkasan Karyawan, dan Detail Audit Log.
func buildAttendanceReportXLSX(rawLogs []any) ([]byte, error) {
	entries := parseAttendanceLogs(rawLogs)

	// 1. Agregasi Rekap Harian (khusus absensi sukses: status == MATCH & action CHECK_IN / CHECK_OUT)
	dailyMap := make(map[string]*dailyAttendanceRow)
	for _, e := range entries {
		if e.Status != "MATCH" || (e.Action != "CHECK_IN" && e.Action != "CHECK_OUT") || !e.HasTime {
			continue
		}
		dateKey := e.CreatedAt.Format("2006-01-02")
		mapKey := dateKey + "|" + e.UserID
		rec, exists := dailyMap[mapKey]
		if !exists {
			rec = &dailyAttendanceRow{
				Date:     dateKey,
				UserID:   e.UserID,
				FullName: e.FullName,
			}
			dailyMap[mapKey] = rec
		}
		if rec.FullName == "" && e.FullName != "" {
			rec.FullName = e.FullName
		}

		switch e.Action {
		case "CHECK_IN":
			// Ambil CHECK_IN paling awal pada hari tersebut
			if !rec.HasCheckIn || e.CreatedAt.Before(rec.CheckInTime) {
				rec.HasCheckIn = true
				rec.CheckInTime = e.CreatedAt
				rec.CheckInStat = e.Punctuality
				if rec.CheckInStat == "" {
					rec.CheckInStat = "ON_TIME"
				}
				if e.DiffMinutes != nil && *e.DiffMinutes > 0 {
					rec.LateMinutes = *e.DiffMinutes
				} else {
					rec.LateMinutes = 0
				}
				rec.InDistance = e.DistanceMeters
				if e.DeviceInfo != "" {
					rec.DeviceInfo = e.DeviceInfo
				}
			}
		case "CHECK_OUT":
			// Ambil CHECK_OUT paling akhir pada hari tersebut
			if !rec.HasCheckOut || e.CreatedAt.After(rec.CheckOutTime) {
				rec.HasCheckOut = true
				rec.CheckOutTime = e.CreatedAt
				rec.CheckOutStat = e.Punctuality
				if rec.CheckOutStat == "" {
					rec.CheckOutStat = "NORMAL"
				}
				if e.DiffMinutes != nil && *e.DiffMinutes > 0 {
					rec.EarlyMinutes = *e.DiffMinutes
				} else {
					rec.EarlyMinutes = 0
				}
				if rec.DeviceInfo == "" && e.DeviceInfo != "" {
					rec.DeviceInfo = e.DeviceInfo
				}
			}
		}
	}

	dailyList := make([]*dailyAttendanceRow, 0, len(dailyMap))
	for _, rec := range dailyMap {
		dailyList = append(dailyList, rec)
	}
	sort.Slice(dailyList, func(i, j int) bool {
		if dailyList[i].Date != dailyList[j].Date {
			return dailyList[i].Date < dailyList[j].Date
		}
		return dailyList[i].UserID < dailyList[j].UserID
	})

	// 2. Agregasi Ringkasan per Karyawan (untuk rekap bulanan / HR payroll)
	empMap := make(map[string]*employeeSummaryRow)
	dailySheetRows := make([][]xlsxCell, 0, len(dailyList))

	for _, d := range dailyList {
		emp, ok := empMap[d.UserID]
		if !ok {
			emp = &employeeSummaryRow{
				UserID:   d.UserID,
				FullName: d.FullName,
			}
			empMap[d.UserID] = emp
		}
		if emp.FullName == "" && d.FullName != "" {
			emp.FullName = d.FullName
		}
		emp.DaysPresent++

		checkInStr := "-"
		checkInStat := "-"
		lateCell := textCell("-", styleCenter)
		if d.HasCheckIn {
			checkInStr = d.CheckInTime.Format("15:04:05")
			checkInStat = d.CheckInStat
			lateCell = numCell(float64(d.LateMinutes), styleInt)
			if d.CheckInStat == "LATE" {
				emp.LateDays++
				emp.TotalLateMin += d.LateMinutes
			} else {
				emp.OnTimeDays++
			}
		}

		checkOutStr := "-"
		checkOutStat := "-"
		earlyCell := textCell("-", styleCenter)
		if d.HasCheckOut {
			checkOutStr = d.CheckOutTime.Format("15:04:05")
			checkOutStat = d.CheckOutStat
			earlyCell = numCell(float64(d.EarlyMinutes), styleInt)
			if d.CheckOutStat == "EARLY_LEAVE" {
				emp.EarlyLeaveDays++
			}
		}

		durCell := textCell("-", styleCenter)
		if d.HasCheckIn && d.HasCheckOut && d.CheckOutTime.After(d.CheckInTime) {
			hrs := math.Round(d.CheckOutTime.Sub(d.CheckInTime).Hours()*100) / 100
			durCell = numCell(hrs, styleDec2)
			emp.TotalWorkHours += hrs
		}

		distCell := textCell("-", styleCenter)
		if d.InDistance != nil {
			distCell = numCell(*d.InDistance, styleDec2)
		}

		displayName := d.FullName
		if displayName == "" {
			displayName = "-"
		}
		dev := d.DeviceInfo
		if dev == "" {
			dev = "-"
		}

		dailySheetRows = append(dailySheetRows, []xlsxCell{
			textCell(d.Date, styleCenter),
			textCell(d.UserID, styleText),
			textCell(displayName, styleText),
			textCell(checkInStr, styleCenter),
			textCell(checkInStat, badgeStyleForStatus(checkInStat)),
			lateCell,
			textCell(checkOutStr, styleCenter),
			textCell(checkOutStat, badgeStyleForStatus(checkOutStat)),
			earlyCell,
			durCell,
			distCell,
			textCell(dev, styleText),
		})
	}

	empList := make([]*employeeSummaryRow, 0, len(empMap))
	for _, emp := range empMap {
		empList = append(empList, emp)
	}
	sort.Slice(empList, func(i, j int) bool {
		return empList[i].UserID < empList[j].UserID
	})

	summarySheetRows := make([][]xlsxCell, 0, len(empList))
	for _, emp := range empList {
		name := emp.FullName
		if name == "" {
			name = "-"
		}
		summarySheetRows = append(summarySheetRows, []xlsxCell{
			textCell(emp.UserID, styleText),
			textCell(name, styleText),
			numCell(float64(emp.DaysPresent), styleInt),
			numCell(float64(emp.OnTimeDays), styleInt),
			numCell(float64(emp.LateDays), styleInt),
			numCell(float64(emp.TotalLateMin), styleInt),
			numCell(float64(emp.EarlyLeaveDays), styleInt),
			numCell(math.Round(emp.TotalWorkHours*100)/100, styleDec2),
		})
	}

	// 3. Sheet Detail Audit Log (urutan kronologis lengkap semua event)
	detailSheetRows := make([][]xlsxCell, 0, len(entries))
	for _, e := range entries {
		timeStr := e.CreatedAtRaw
		if e.HasTime {
			timeStr = e.CreatedAt.Format("2006-01-02 15:04:05")
		}
		name := e.FullName
		if name == "" {
			name = "-"
		}
		punct := e.Punctuality
		if punct == "" {
			punct = "-"
		}
		diffCell := textCell("-", styleCenter)
		if e.DiffMinutes != nil {
			diffCell = numCell(float64(*e.DiffMinutes), styleInt)
		}
		simCell := textCell("-", styleCenter)
		if e.SimilarityScore != nil {
			simCell = numCell(*e.SimilarityScore, styleDec4)
		}
		detCell := textCell("-", styleCenter)
		if e.DetScore != nil {
			detCell = numCell(*e.DetScore, styleDec4)
		}
		distCell := textCell("-", styleCenter)
		if e.DistanceMeters != nil {
			distCell = numCell(*e.DistanceMeters, styleDec2)
		}
		latCell := textCell("-", styleCenter)
		if e.Latitude != nil {
			latCell = numCell(*e.Latitude, styleDec4)
		}
		lngCell := textCell("-", styleCenter)
		if e.Longitude != nil {
			lngCell = numCell(*e.Longitude, styleDec4)
		}
		latMsCell := textCell("-", styleCenter)
		if e.LatencyMS != nil {
			latMsCell = numCell(*e.LatencyMS, styleDec2)
		}
		dev := e.DeviceInfo
		if dev == "" {
			dev = "-"
		}

		detailSheetRows = append(detailSheetRows, []xlsxCell{
			textCell(timeStr, styleCenter),
			textCell(e.UserID, styleText),
			textCell(name, styleText),
			textCell(e.Action, styleCenter),
			textCell(e.Status, badgeStyleForStatus(e.Status)),
			textCell(punct, badgeStyleForStatus(punct)),
			diffCell,
			simCell,
			detCell,
			distCell,
			latCell,
			lngCell,
			latMsCell,
			textCell(dev, styleText),
			textCell(e.RequestID, styleText),
		})
	}

	sheets := []xlsxSheet{
		{
			Name: "Rekap Harian",
			Headers: []string{
				"Tanggal",
				"User ID",
				"Nama Lengkap",
				"Jam Masuk (WIB)",
				"Status Masuk",
				"Telat (Menit)",
				"Jam Pulang (WIB)",
				"Status Pulang",
				"Pulang Awal (Menit)",
				"Durasi Kerja (Jam)",
				"Jarak Masuk (m)",
				"Perangkat",
			},
			Rows: dailySheetRows,
		},
		{
			Name: "Ringkasan Karyawan",
			Headers: []string{
				"User ID",
				"Nama Lengkap",
				"Total Hari Hadir",
				"Tepat Waktu",
				"Terlambat",
				"Total Menit Telat",
				"Pulang Awal",
				"Total Jam Kerja",
			},
			Rows: summarySheetRows,
		},
		{
			Name: "Detail Audit Log",
			Headers: []string{
				"Waktu (WIB)",
				"User ID",
				"Nama Lengkap",
				"Aksi",
				"Status",
				"Ketepatan Waktu",
				"Selisih (Menit)",
				"Similarity",
				"Det Score",
				"Jarak Kantor (m)",
				"Latitude",
				"Longitude",
				"Latency (ms)",
				"Perangkat",
				"Request ID",
			},
			Rows: detailSheetRows,
		},
	}

	return buildXLSXWorkbook(sheets)
}
