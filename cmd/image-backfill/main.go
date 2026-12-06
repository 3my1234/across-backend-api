// image-backfill makes small display versions of pictures uploaded before image
// processing was switched on. Originals are kept and listings are not edited.
// Usage: image-backfill            (measure only)
//        image-backfill -apply     (store small versions, print the link mapping)
package main

import (
	"context"
	"flag"
	"log"
	"os"
	"time"

	"across/backend/internal/config"
	"across/backend/internal/controllers"
	"across/backend/internal/db"
)

func main() {
	apply := flag.Bool("apply", false, "store the small versions")
	flag.Parse()
	cfg := config.Load()
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Minute)
	defer cancel()
	store, err := db.New(ctx, cfg)
	if err != nil {
		log.Fatalf("database: %v", err)
	}
	defer store.Close()
	if err = controllers.BackfillProviderImages(ctx, store.PG, cfg, *apply, os.Stdout); err != nil {
		log.Fatalf("backfill: %v", err)
	}
}
