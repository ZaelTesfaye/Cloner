package config

import (
	"log"
	"os"
	"strconv"
	"time"

	"github.com/joho/godotenv"
)

type Config struct {
	OutputDir        string
	MaxPages         int
	MaxDepth         int
	PageTimeout      time.Duration
	MaxPageTime      time.Duration
	IdleWait         time.Duration
	ScrollSteps      int
	Headless         bool
	ChromePath       string
	ServeAddr        string
	MaxResourceBytes int64
}

// AppConfig is the global config instance
var AppConfig *Config

func LoadConfig() {
	// .env is optional, every setting has a default
	_ = godotenv.Load()

	AppConfig = &Config{
		OutputDir:        getString("OUTPUT_DIR", "clones"),
		MaxPages:         getInt("MAX_PAGES", 50),
		MaxDepth:         getInt("MAX_DEPTH", 3),
		PageTimeout:      getDuration("PAGE_TIMEOUT", 45*time.Second),
		MaxPageTime:      getDuration("MAX_PAGE_TIME", 5*time.Minute),
		IdleWait:         getDuration("IDLE_WAIT", 2*time.Second),
		ScrollSteps:      getInt("SCROLL_STEPS", 40),
		Headless:         getBool("HEADLESS", true),
		ChromePath:       getString("CHROME_PATH", ""),
		ServeAddr:        getString("SERVE_ADDR", "localhost:8080"),
		MaxResourceBytes: int64(getInt("MAX_RESOURCE_MB", 300)) << 20,
	}
}

func getString(key, fallback string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return fallback
}

func getInt(key string, fallback int) int {
	value := os.Getenv(key)
	if value == "" {
		return fallback
	}
	n, err := strconv.Atoi(value)
	if err != nil {
		log.Fatalf("Invalid number(%s) value: %s", key, value)
	}
	return n
}

func getBool(key string, fallback bool) bool {
	value := os.Getenv(key)
	if value == "" {
		return fallback
	}
	b, err := strconv.ParseBool(value)
	if err != nil {
		log.Fatalf("Invalid boolean(%s) value: %s", key, value)
	}
	return b
}

func getDuration(key string, fallback time.Duration) time.Duration {
	value := os.Getenv(key)
	if value == "" {
		return fallback
	}
	duration, err := time.ParseDuration(value)
	if err != nil {
		log.Fatalf("Invalid duration(%s) value: %s", key, value)
	}
	return duration
}
