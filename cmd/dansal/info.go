package main

import (
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"time"
)

type ServiceInfo struct {
	Service                  string `json:"service"`
	Version                  string `json:"version"`
	BuildTime                string `json:"build_time"`
	TotalEvents              int    `json:"total_events"`
	PublishedEvents          int    `json:"published_events"`
	UpcomingEvents           int    `json:"upcoming_events"`
	TotalUsers               int    `json:"total_users"`
	ActiveUsersMonth         int    `json:"active_users_month"`    // #2017: signed in within 30 days
	ActiveUsersHalfyear      int    `json:"active_users_halfyear"` // #2017: within 180 days
	BoardEntries             int    `json:"board_entries"`
	TotalOrganizations       int    `json:"total_organizations"`
	TotalLocations           int    `json:"total_locations"`
	DBSizeBytes              int64  `json:"db_size_bytes"`
	ImagesSizeBytes          int64  `json:"images_size_bytes"`
	SelfRegistrationEnabled  bool   `json:"self_registration_enabled"`
	TelegramChannelAvailable bool   `json:"telegram_channel_available"`
	// MatrixAvailable: a Matrix bot is configured, so login links and
	// verification can go via Matrix (#2335).
	MatrixAvailable bool `json:"matrix_available"`
	// PasswordPolicy lets the web forms show the rules before submission (#1739).
	PasswordPolicy PasswordConfig `json:"password_policy"`
	// Timezone is the instance's IANA zone (server.timezone), so the web
	// front end buckets dates ("today", "this weekend") in the same zone the
	// API formats event times in (#1911).
	Timezone string `json:"timezone"`
}

// GET /api/v1/info
func getInfo(w http.ResponseWriter, r *http.Request) {
	var total, published, upcoming int

	if err := db.QueryRow(`SELECT COUNT(*) FROM events`).Scan(&total); err != nil {
		writeInternalError(w, err)
		return
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM events WHERE is_published = 1`).Scan(&published); err != nil {
		writeInternalError(w, err)
		return
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM events WHERE is_published = 1 AND start_time > ?`, now()).Scan(&upcoming); err != nil {
		writeInternalError(w, err)
		return
	}

	var totalUsers, boardEntries, totalOrgs, totalLocations int
	db.QueryRow(`SELECT COUNT(*) FROM users WHERE disabled=0 AND email_verified=1`).Scan(&totalUsers)
	var activeMonth, activeHalfyear int
	nowUnix := time.Now().Unix()
	db.QueryRow(`SELECT COUNT(*) FROM users WHERE disabled=0 AND email_verified=1 AND last_active_at >= ?`, nowUnix-30*86400).Scan(&activeMonth)
	db.QueryRow(`SELECT COUNT(*) FROM users WHERE disabled=0 AND email_verified=1 AND last_active_at >= ?`, nowUnix-180*86400).Scan(&activeHalfyear)
	db.QueryRow(`SELECT COUNT(*) FROM contact_posts WHERE email_verified=1`).Scan(&boardEntries)
	db.QueryRow(`SELECT COUNT(*) FROM organizations`).Scan(&totalOrgs)
	db.QueryRow(`SELECT COUNT(*) FROM locations`).Scan(&totalLocations)

	var dbSize int64
	if fi, err := os.Stat(config.Server.DBPath); err == nil {
		dbSize = fi.Size()
	}
	var imagesSize int64
	filepath.WalkDir(config.Server.ImagesDir, func(_ string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			if fi, err := d.Info(); err == nil {
				imagesSize += fi.Size()
			}
		}
		return nil
	})

	info := ServiceInfo{
		Service:                  "dansal",
		Version:                  Version,
		BuildTime:                BuildTime,
		TotalEvents:              total,
		PublishedEvents:          published,
		UpcomingEvents:           upcoming,
		TotalUsers:               totalUsers,
		ActiveUsersMonth:         activeMonth,
		ActiveUsersHalfyear:      activeHalfyear,
		BoardEntries:             boardEntries,
		TotalOrganizations:       totalOrgs,
		TotalLocations:           totalLocations,
		DBSizeBytes:              dbSize,
		ImagesSizeBytes:          imagesSize,
		SelfRegistrationEnabled:  selfRegEnabled(),
		TelegramChannelAvailable: config.Server.TelegramBotToken != "",
		MatrixAvailable:          config.Server.MatrixHomeserver != "" && config.Server.MatrixAccessToken != "",
		PasswordPolicy:           activePasswordPolicy(),
		Timezone:                 instanceTimezone.String(),
	}

	writeJSON(w, info)
}

func now() int64 {
	return time.Now().Unix()
}
