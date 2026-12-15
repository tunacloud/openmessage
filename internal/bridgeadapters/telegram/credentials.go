package telegram

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

type Credentials struct {
	ID   int    `json:"api_id"`
	Hash string `json:"api_hash"`
}

func ParseCredentials(id, hash string) (Credentials, error) {
	number, err := strconv.ParseInt(strings.TrimSpace(id), 10, 32)
	hash = strings.TrimSpace(hash)
	if err != nil || number <= 0 || hash == "" || len(hash) > 128 || strings.ContainsAny(hash, " \t\r\n") {
		return Credentials{}, errors.New("enter a valid Telegram API ID and hash")
	}
	return Credentials{ID: int(number), Hash: hash}, nil
}

func LoadCredentials(dataDir string) (Credentials, error) {
	data, err := os.ReadFile(filepath.Join(dataDir, "telegram", "api.json"))
	if errors.Is(err, os.ErrNotExist) {
		return Credentials{}, nil
	}
	if err != nil {
		return Credentials{}, err
	}
	var credentials Credentials
	if err := json.Unmarshal(data, &credentials); err != nil {
		return Credentials{}, errors.New("saved Telegram credentials could not be read")
	}
	return ParseCredentials(strconv.Itoa(credentials.ID), credentials.Hash)
}

func SaveCredentials(dataDir string, credentials Credentials) error {
	dir := filepath.Join(dataDir, "telegram")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	data, err := json.Marshal(credentials)
	if err != nil {
		return err
	}
	return writePrivateFile(filepath.Join(dir, "api.json"), data)
}

func HasSession(dataDir string) bool {
	_, err := os.Stat(filepath.Join(dataDir, "telegram", "session.json"))
	return err == nil
}

// SetCredentials expects the caller to stop the existing pairing or connection before replacing credentials.
func (a *Adapter) SetCredentials(credentials Credentials) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.appID, a.appHash = credentials.ID, credentials.Hash
}
