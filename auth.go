package main

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"golang.org/x/crypto/bcrypt"
)

var errCredentialsInitialized = errors.New("账号已初始化，请直接登录")

type authCredential struct {
	Username     string `json:"username"`
	PasswordHash string `json:"password_hash"`
}

type authStore struct {
	path string
	mu   sync.RWMutex
	cred *authCredential
}

func newAuthStore(dataDir string) (*authStore, error) {
	s := &authStore{path: filepath.Join(dataDir, "auth.json")}
	data, err := os.ReadFile(s.path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return s, nil
		}
		return nil, err
	}
	var cred authCredential
	if err := json.Unmarshal(data, &cred); err != nil {
		return nil, errors.New("auth.json is invalid")
	}
	if strings.TrimSpace(cred.Username) == "" || cred.PasswordHash == "" {
		return nil, errors.New("auth.json is incomplete")
	}
	s.cred = &cred
	return s, nil
}

func validateCredentials(username, password string, requirePassword bool) (string, error) {
	username = strings.TrimSpace(username)
	if username == "" {
		return "", errors.New("账号不能为空")
	}
	if len(username) > 64 {
		return "", errors.New("账号不能超过 64 个字符")
	}
	if requirePassword && password == "" {
		return "", errors.New("密码不能为空")
	}
	if len(password) > 72 {
		return "", errors.New("密码不能超过 72 字节")
	}
	return username, nil
}

func (s *authStore) hasCredentials() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.cred != nil
}

func (s *authStore) username() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.cred == nil {
		return ""
	}
	return s.cred.Username
}

func (s *authStore) verify(username, password string) bool {
	s.mu.RLock()
	cred := s.cred
	s.mu.RUnlock()
	if cred == nil {
		return false
	}
	userOK := subtle.ConstantTimeCompare([]byte(strings.TrimSpace(username)), []byte(cred.Username)) == 1
	passOK := bcrypt.CompareHashAndPassword([]byte(cred.PasswordHash), []byte(password)) == nil
	return userOK && passOK
}

func (s *authStore) setCredentials(username, password string) error {
	username, err := validateCredentials(username, password, true)
	if err != nil {
		return err
	}
	return s.save(username, password, true)
}

func (s *authStore) updateCredentials(username, password string) error {
	username, err := validateCredentials(username, password, false)
	if err != nil {
		return err
	}
	return s.save(username, password, false)
}

func (s *authStore) save(username, password string, initialize bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if initialize && s.cred != nil {
		return errCredentialsInitialized
	}
	var hash string
	if password != "" {
		hashed, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
		if err != nil {
			return errors.New("密码加密失败")
		}
		hash = string(hashed)
	} else if s.cred != nil {
		hash = s.cred.PasswordHash
	} else {
		return errors.New("请设置密码")
	}
	cred := &authCredential{Username: username, PasswordHash: hash}
	data, err := json.MarshalIndent(cred, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0o755); err != nil {
		return err
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, s.path); err != nil {
		return err
	}
	s.cred = cred
	return nil
}
