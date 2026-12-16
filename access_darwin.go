package main

import (
	"os"
	"time"
)

func accessed(info os.FileInfo) time.Time {
	return time.Unix(metadata(info).Atimespec.Unix())
}
