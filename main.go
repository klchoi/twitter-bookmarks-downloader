package main

import (
	"flag"

	"github.com/rotisserie/eris"
)

func main() {
	importLegacy := flag.Bool("import-legacy", false, "Import legacy JSON files from tweets/ directory")
	reparseMedia := flag.Bool("reparse-media", false, "Scan DB for all tweets with video/GIF and re-parse them from RawJSON")
	flag.Parse()

	// 1. Initialize Logger
	err := InitLogger("logs")
	if err != nil {
		panic(err)
	}
	defer CloseLogger()

	// 2. Initialize Database
	err = InitDB("bookmarks.db")
	if err != nil {
		FatalError(eris.Wrap(err, "Failed to init DB"))
	}
	PrintInfo("Database initialized successfully")

	// Read-only diagnostic: list bookmarks embedding another post's video
	// with no media row (visible via `fune logs`). Cheap single query.
	LogVideoEmbedReport()
	// One-time self-heal for the card-video suffix bug's garbage rows.
	HealGarbageMedia()
	// One-time rename of legacy twitter-* filenames to @user-* names.
	MigrateLegacyFilenames()
	// Failed-download inventory (visible via `fune logs`).
	LogFailedMedia()

	// Special Mode: Reparse all media tweets
	if *reparseMedia {
		ReparseMediaTweets()
		return
	}

	// Special Mode: Import Legacy Data
	if *importLegacy {
		if err := ImportLegacyData("tweets"); err != nil {
			FatalError(err)
		}
		return // Exit after import
	}

	// 3. Start Background Download Worker
	go StartDownloadWorker()

	// 4. Start HTTP Server
	if err := StartServer(":41008"); err != nil {
		FatalError(eris.Wrap(err, "Server failed"))
	}
}
