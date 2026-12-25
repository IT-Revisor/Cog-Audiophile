package main

import (
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

const AppName = "Music Streaming Server"
const AppVersion = "1.1.0"
const ConfigFileName = "config.json"

type Config struct {
	MusicDir       string   `json:"music_dir"`
	Host           string   `json:"host"`
	Port           int      `json:"port"`
	LogFile        string   `json:"log_file"`
	DetailedLog    bool     `json:"detailed_log"`
	CacheTTLSec    int      `json:"cache_ttl_seconds"`
	Extensions     []string `json:"extensions"`
	IgnoreHidden   bool     `json:"ignore_hidden"`
}

type Track struct {
	Album    string  `json:"album"`
	Title    string  `json:"title"`
	File     string  `json:"file"`
	Size     int64   `json:"size"`
	Duration float64 `json:"duration"`
	URL      string  `json:"url"`
}

var (
	cfg          Config
	allowedExts  map[string]bool
	cacheMu      sync.RWMutex
	cachedJSON   []byte
	cachedCount  int
	lastScanTime time.Time
)

func loadOrCreateConfig() Config {
	defaultCfg := Config{
		MusicDir:     `D:\Music`,
		Host:         "0.0.0.0",
		Port:         8088,
		LogFile:      "streaming_server.log",
		DetailedLog:  true,
		CacheTTLSec:  300,
		Extensions:   []string{".dsf", ".dff", ".flac", ".mp3", ".m4a", ".wav", ".wv", ".ape", ".opus", ".ogg"},
		IgnoreHidden: true,
	}

	data, err := os.ReadFile(ConfigFileName)
	if err != nil {
		// Если конфига нет — создаём аккуратный config.json по умолчанию
		out, _ := json.MarshalIndent(defaultCfg, "", "  ")
		_ = os.WriteFile(ConfigFileName, out, 0644)
		fmt.Printf("[%s] Создан файл конфигурации по умолчанию: %s\n", AppName, ConfigFileName)
		return defaultCfg
	}

	var loaded Config
	if err := json.Unmarshal(data, &loaded); err != nil {
		fmt.Printf("[ОШИБКА] Некорректный JSON в %s: %v. Использую настройки по умолчанию.\n", ConfigFileName, err)
		return defaultCfg
	}

	// Заполняем пустые поля значениями по умолчанию
	if loaded.MusicDir == "" {
		loaded.MusicDir = defaultCfg.MusicDir
	}
	if loaded.Host == "" {
		loaded.Host = defaultCfg.Host
	}
	if loaded.Port == 0 {
		loaded.Port = defaultCfg.Port
	}
	if loaded.LogFile == "" {
		loaded.LogFile = defaultCfg.LogFile
	}
	if len(loaded.Extensions) == 0 {
		loaded.Extensions = defaultCfg.Extensions
	}

	return loaded
}

func setupLogger(logPath string) *os.File {
	f, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0666)
	if err != nil {
		log.Fatalf("Не удалось открыть файл лога %s: %v", logPath, err)
	}
	log.SetOutput(io.MultiWriter(os.Stdout, f))
	log.SetFlags(log.Ldate | log.Ltime | log.Lmicroseconds)
	return f
}

func normalizeDir(dir string) string {
	// Убирает лишние слэши в конце (D:\Music\ -> D:\Music), но корректно оставляет корень диска (D:\)
	cleaned := filepath.Clean(strings.TrimSpace(dir))
	abs, err := filepath.Abs(cleaned)
	if err != nil {
		return cleaned
	}
	return abs
}

func scanLibrary(rootDir string) ([]byte, int) {
	start := time.Now()
	var tracks []Track
	dirsScanned := 0

	log.Printf("[SCAN START] Сканирование папки: %s", rootDir)

	err := filepath.WalkDir(rootDir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			log.Printf("[SCAN WARN] Ошибка доступа к %s: %v", path, err)
			return nil
		}

		name := d.Name()
		if cfg.IgnoreHidden && strings.HasPrefix(name, ".") && path != rootDir {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}

		if d.IsDir() {
			dirsScanned++
			if cfg.DetailedLog {
				log.Printf("[SCAN DIR] %s", path)
			}
			return nil
		}

		ext := strings.ToLower(filepath.Ext(name))
		if !allowedExts[ext] {
			return nil
		}

		info, infoErr := d.Info()
		var fileSize int64
		if infoErr == nil {
			fileSize = info.Size()
		}

		rel, _ := filepath.Rel(rootDir, path)
		relSlash := filepath.ToSlash(rel)
		parts := strings.Split(relSlash, "/")
		var escapedParts []string
		for _, p := range parts {
			escapedParts = append(escapedParts, url.PathEscape(p))
		}

		album := filepath.Base(filepath.Dir(path))
		title := strings.TrimSuffix(name, filepath.Ext(name))
		streamURL := "/stream/" + strings.Join(escapedParts, "/")

		if cfg.DetailedLog {
			log.Printf("  + Трек: %s (%.2f МБ) -> %s", relSlash, float64(fileSize)/(1024*1024), streamURL)
		}

		tracks = append(tracks, Track{
			Album:    album,
			Title:    title,
			File:     name,
			Size:     fileSize,
			Duration: 0,
			URL:      streamURL,
		})
		return nil
	})

	if err != nil {
		log.Printf("[SCAN ERROR] %v", err)
	}

	sort.Slice(tracks, func(i, j int) bool {
		return tracks[i].URL < tracks[j].URL
	})

	payload, _ := json.MarshalIndent(tracks, "", "  ")
	log.Printf("[SCAN DONE] Папок: %d | Треков: %d | JSON: %d байт | Время: %v",
		dirsScanned, len(tracks), len(payload), time.Since(start))

	return payload, len(tracks)
}

func getLibraryData(rootDir string, forceRescan bool) ([]byte, int) {
	cacheMu.RLock()
	valid := !forceRescan && len(cachedJSON) > 0 && (cfg.CacheTTLSec <= 0 || time.Since(lastScanTime) < time.Duration(cfg.CacheTTLSec)*time.Second)
	if valid {
		data, count := cachedJSON, cachedCount
		cacheMu.RUnlock()
		log.Printf("[CACHE HIT] Отдаю библиотеку из кэша (%d треков)", count)
		return data, count
	}
	cacheMu.RUnlock()

	cacheMu.Lock()
	defer cacheMu.Unlock()

	payload, count := scanLibrary(rootDir)
	cachedJSON = payload
	cachedCount = count
	lastScanTime = time.Now()
	return payload, count
}

func main() {
	cfg = loadOrCreateConfig()

	// Аргумент командной строки имеет приоритет над config.json
	if len(os.Args) > 1 && strings.TrimSpace(os.Args[1]) != "" {
		cfg.MusicDir = os.Args[1]
	}

	rootDir := normalizeDir(cfg.MusicDir)

	logFile := setupLogger(cfg.LogFile)
	defer logFile.Close()

	allowedExts = make(map[string]bool)
	for _, ext := range cfg.Extensions {
		e := strings.ToLower(strings.TrimSpace(ext))
		if !strings.HasPrefix(e, ".") {
			e = "." + e
		}
		allowedExts[e] = true
	}

	log.Printf("==================================================")
	log.Printf("%s v%s", AppName, AppVersion)
	log.Printf("Папка музыки: %s", rootDir)
	log.Printf("Адрес: http://%s:%d", cfg.Host, cfg.Port)
	log.Printf("Кэш библиотеки: %d сек | Детальный лог: %v", cfg.CacheTTLSec, cfg.DetailedLog)
	log.Printf("==================================================")

	if st, err := os.Stat(rootDir); err != nil || !st.IsDir() {
		log.Printf("[ВНИМАНИЕ] Папка '%s' не найдена или недоступна! Проверьте %s", rootDir, ConfigFileName)
	} else {
		// Предварительное сканирование при старте сервера
		go getLibraryData(rootDir, true)
	}

	fs := http.StripPrefix("/stream/", http.FileServer(http.Dir(rootDir)))

	http.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		log.Printf("[REQ] %s %s | Client: %s | Range: %s", r.Method, r.URL.Path, r.RemoteAddr, r.Header.Get("Range"))

		// 1. Потоковая отдача аудио с Range-перемоткой
		if strings.HasPrefix(r.URL.Path, "/stream/") {
			fs.ServeHTTP(w, r)
			log.Printf("[STREAM] %s завершён за %v", r.URL.Path, time.Since(start))
			return
		}

		// 2. Принудительное пересканирование папки (http://IP:8088/api/rescan)
		if r.URL.Path == "/api/rescan" {
			payload, count := getLibraryData(rootDir, true)
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.WriteHeader(http.StatusOK)
			w.Write(payload)
			log.Printf("[RESP 200] Принудительное обновление завершено: %d треков", count)
			return
		}

		// 3. Получение списка треков (работает и по /, и по /api/library)
		if r.URL.Path == "/" || r.URL.Path == "/api/library" {
			payload, count := getLibraryData(rootDir, false)
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.Header().Set("Content-Length", fmt.Sprintf("%d", len(payload)))
			w.WriteHeader(http.StatusOK)
			w.Write(payload)
			log.Printf("[RESP 200] Отправлено треков: %d (%d байт) за %v", count, len(payload), time.Since(start))
			return
		}

		log.Printf("[RESP 404] Неизвестный запрос: %s", r.URL.Path)
		http.NotFound(w, r)
	})

	addr := fmt.Sprintf("%s:%d", cfg.Host, cfg.Port)
	if err := http.ListenAndServe(addr, nil); err != nil {
		log.Fatalf("[FATAL] Ошибка запуска сервера: %v", err)
	}
}
