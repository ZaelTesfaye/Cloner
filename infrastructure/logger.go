package infrastructure

import (
	"log"
	"os"
)

var Log *log.Logger

func InitLogger() {
	// Progress goes to the terminal, this is a command line tool
	Log = log.New(os.Stdout, "", log.Ltime)
}
