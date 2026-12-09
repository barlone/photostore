// Package config читает настройки сервера из config.ini.
package config

import (
	"fmt"
	"math"
	"net"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"gopkg.in/ini.v1"
)

// MinTokenLen - минимальная длина API-токена: с коротким токеном сервер не стартует.
const MinTokenLen = 16

type Config struct {
	Addr     string // host:port для net/http
	APIToken string

	StoreDir string // абсолютный путь к папке хранилища картинок

	DatabaseURL        string // строка подключения pgx (URL или key=value)
	DBMaxConns         int32
	DBQueryTimeout     time.Duration // таймаут одного запроса к БД (кроме поиска дублей)
	MigrateOnStart     bool
	MaxUploadBytes     int64
	MaxFaceSearchBytes int64
	MaxImagePixels     int64
	MaxParallelJPEG    int   // одновременных декодирований JPEG; 0 - по числу ядер
	MaxDecodeBytes     int64 // общая память одновременных проверок JPEG
	MaxParallelUploads int   // одновременных загрузок; 0 - значение по умолчанию сервера
}

// Load читает ini-файл. Относительный store.dir считается от папки, где лежит файл конфигурации.
func Load(path string) (*Config, error) {
	// Комментарии - только отдельной строкой: ; и # могут встречаться в паролях и токенах.
	// Перенос строки через "\" в конце отключён: пароль может оканчиваться на "\", и следующая строка
	// файла стала бы его продолжением.
	f, err := ini.LoadSources(ini.LoadOptions{Insensitive: true, IgnoreInlineComment: true, IgnoreContinuation: true}, path)
	if err != nil {
		return nil, fmt.Errorf("чтение %s: %w", path, err)
	}
	baseDir, err := filepath.Abs(filepath.Dir(path))
	if err != nil {
		return nil, err
	}

	srv := f.Section("server")
	db := f.Section("database")
	lim := f.Section("limits")
	v := &values{}
	c := &Config{
		Addr:     net.JoinHostPort(srv.Key("host").MustString("127.0.0.1"), strconv.Itoa(v.int(srv, "port", 8000))),
		APIToken: strings.TrimSpace(srv.Key("api_token").String()),

		StoreDir: f.Section("store").Key("dir").MustString("store"),

		DBMaxConns:     int32(v.int(db, "max_conns", 10)),
		DBQueryTimeout: time.Duration(v.float(db, "query_timeout_sec", 30) * float64(time.Second)),
		MigrateOnStart: v.bool(db, "migrate", true),

		MaxUploadBytes:     int64(v.float(lim, "max_upload_mb", 20) * 1024 * 1024),
		MaxFaceSearchBytes: int64(faceSearchKB(lim, v) * 1024),
		MaxImagePixels:     int64(v.float(lim, "max_image_mpix", 80) * 1_000_000),
		MaxParallelJPEG:    v.int(lim, "max_parallel_decode", 0),
		MaxDecodeBytes:     int64(v.float(lim, "max_decode_memory_mb", 2048) * 1024 * 1024),
		MaxParallelUploads: v.int(lim, "max_parallel_uploads", 0),
	}
	if !filepath.IsAbs(c.StoreDir) {
		c.StoreDir = filepath.Join(baseDir, c.StoreDir)
	}
	if c.DatabaseURL, err = databaseURL(db, v); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if v.err != nil {
		return nil, fmt.Errorf("%s: %w", path, v.err)
	}
	if err := c.validate(); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return c, nil
}

// databaseURL: явный dsn имеет приоритет, иначе URL собирается из отдельных полей
// (url.UserPassword экранирует спецсимволы в пароле).
func databaseURL(s *ini.Section, v *values) (string, error) {
	if dsn := strings.TrimSpace(s.Key("dsn").String()); dsn != "" {
		return dsn, nil
	}
	name := s.Key("dbname").String()
	if name == "" {
		return "", fmt.Errorf("[database]: задайте dsn или dbname/user/password")
	}
	u := url.URL{
		Scheme: "postgres",
		Host:   net.JoinHostPort(s.Key("host").MustString("localhost"), strconv.Itoa(v.int(s, "port", 5432))),
		Path:   "/" + name,
	}
	if user := s.Key("user").String(); user != "" {
		if pw := s.Key("password").String(); pw != "" {
			u.User = url.UserPassword(user, pw)
		} else {
			u.User = url.User(user)
		}
	}
	q := url.Values{}
	q.Set("sslmode", s.Key("sslmode").MustString("prefer"))
	q.Set("application_name", "photostore")
	u.RawQuery = q.Encode()
	return u.String(), nil
}

func (c *Config) validate() error {
	switch {
	case len(c.APIToken) < MinTokenLen:
		return fmt.Errorf("[server] api_token должен быть задан и быть не короче %d символов", MinTokenLen)
	case c.MaxUploadBytes <= 0 || c.MaxFaceSearchBytes <= 0 || c.MaxImagePixels <= 0 || c.MaxDecodeBytes <= 0:
		return fmt.Errorf("[limits]: ограничения должны быть положительными")
	case c.DBMaxConns <= 0:
		return fmt.Errorf("[database] max_conns должен быть положительным")
	case c.DBQueryTimeout < time.Second:
		return fmt.Errorf("[database] query_timeout_sec должен быть не меньше 1")
	}
	return nil
}

// faceSearchKB - лимит поля facesearch: max_facesearch_kb, а в старых ini-файлах - max_meta_kb
// (поле называлось meta).
func faceSearchKB(lim *ini.Section, v *values) float64 {
	if !lim.HasKey("max_facesearch_kb") && lim.HasKey("max_meta_kb") {
		return v.float(lim, "max_meta_kb", 256)
	}
	return v.float(lim, "max_facesearch_kb", 256)
}

// values читает числа и флаги из ini и запоминает первую ошибку разбора. Отсутствующий или пустой ключ
// даёт значение по умолчанию, а опечатка ("port = 80o0") - ошибку: молча взятое значение по умолчанию
// хуже отказа стартовать.
type values struct{ err error }

func (v *values) raw(s *ini.Section, key string) (string, bool) {
	if !s.HasKey(key) {
		return "", false
	}
	txt := strings.TrimSpace(s.Key(key).String())
	return txt, txt != ""
}

func (v *values) fail(s *ini.Section, key, txt, want string) {
	if v.err == nil {
		v.err = fmt.Errorf("[%s] %s = %q: ожидается %s", s.Name(), key, txt, want)
	}
}

func (v *values) int(s *ini.Section, key string, def int) int {
	txt, ok := v.raw(s, key)
	if !ok {
		return def
	}
	n, err := strconv.Atoi(txt)
	if err != nil {
		v.fail(s, key, txt, "целое число")
		return def
	}
	return n
}

func (v *values) float(s *ini.Section, key string, def float64) float64 {
	txt, ok := v.raw(s, key)
	if !ok {
		return def
	}
	x, err := strconv.ParseFloat(txt, 64)
	if err != nil || math.IsNaN(x) || math.IsInf(x, 0) {
		v.fail(s, key, txt, "число")
		return def
	}
	return x
}

func (v *values) bool(s *ini.Section, key string, def bool) bool {
	txt, ok := v.raw(s, key)
	if !ok {
		return def
	}
	b, err := s.Key(key).Bool()
	if err != nil {
		v.fail(s, key, txt, "true или false")
		return def
	}
	return b
}
