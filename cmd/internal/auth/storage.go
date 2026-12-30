package auth

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"time"

	"github.com/gofrs/flock"
	"github.com/zalando/go-keyring"
)

const (
	keyringService  = "inngest-cli"
	metadataFile    = "auth.json"
	refreshLockFile = "auth-refresh.lock"
	storageKeyring  = "keyring"
	storageFile     = "file"
)

var ErrNotLoggedIn = errors.New("not logged in")

type Metadata struct {
	Issuer               string    `json:"issuer"`
	Resource             string    `json:"resource"`
	ClientID             string    `json:"client_id"`
	SessionID            string    `json:"session_id"`
	SessionExpiresAt     time.Time `json:"session_expires_at"`
	AccountID            string    `json:"account_id"`
	AccountName          string    `json:"account_name"`
	ResourceBoundaryMode string    `json:"resource_boundary_mode"`
	WorkspaceID          *string   `json:"workspace_id,omitempty"`
	WorkspaceName        string    `json:"workspace_name,omitempty"`
	Scopes               []string  `json:"scopes"`
	Storage              string    `json:"storage"`
	UpdatedAt            time.Time `json:"updated_at"`
}

type Credential struct {
	AccessToken  string    `json:"access_token"`
	RefreshToken string    `json:"refresh_token"`
	TokenType    string    `json:"token_type"`
	Expiry       time.Time `json:"expiry"`
}

type keyringStore interface {
	Get(service, user string) (string, error)
	Set(service, user, password string) error
	Delete(service, user string) error
}

type systemKeyring struct{}

func (systemKeyring) Get(service, user string) (string, error) {
	return keyring.Get(service, user)
}

func (systemKeyring) Set(service, user, password string) error {
	return keyring.Set(service, user, password)
}

func (systemKeyring) Delete(service, user string) error {
	return keyring.Delete(service, user)
}

type Store struct {
	dir       string
	keyring   keyringStore
	writeFile func(string, any, fs.FileMode) error
}

func NewStore() (*Store, error) {
	dir, err := configDir()
	if err != nil {
		return nil, err
	}
	return &Store{dir: dir, keyring: systemKeyring{}, writeFile: writeJSONFile}, nil
}

func newStore(dir string, keyring keyringStore) *Store {
	return &Store{dir: dir, keyring: keyring, writeFile: writeJSONFile}
}

// login, logout, and refresh share one lock so they cannot overwrite each other
func (s *Store) Lock(ctx context.Context) (func(), error) {
	// another process may be waiting on an OS credential prompt
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return nil, err
	}
	lock := flock.New(s.refreshLockPath())
	locked, err := lock.TryLockContext(ctx, 50*time.Millisecond)
	if err != nil {
		return nil, fmt.Errorf("lock OAuth credentials: %w", err)
	}
	if !locked {
		return nil, errors.New("lock OAuth credentials")
	}
	return func() { _ = lock.Unlock() }, nil
}

func (s *Store) Save(metadata Metadata, credential Credential, insecure bool) error {
	if metadata.Resource == "" || metadata.SessionID == "" || credential.AccessToken == "" || credential.RefreshToken == "" {
		return errors.New("OAuth credential is incomplete")
	}
	previous, _ := s.Metadata()
	secret, err := json.Marshal(credential)
	if err != nil {
		return fmt.Errorf("encode OAuth credential: %w", err)
	}
	// save the secret before metadata points to it
	metadata.Storage = storageKeyring
	if insecure {
		metadata.Storage = storageFile
		if err := s.writeFile(s.credentialPath(&metadata), credential, 0o600); err != nil {
			return fmt.Errorf("write OAuth credential: %w", err)
		}
	} else if err := s.keyring.Set(keyringService, keyringUser(&metadata), string(secret)); err != nil {
		return fmt.Errorf("store OAuth credential in the OS credential store: %w", err)
	}
	metadata.UpdatedAt = time.Now().UTC()
	if err := s.writeFile(filepath.Join(s.dir, metadataFile), metadata, 0o600); err != nil {
		if previous == nil || credentialLocation(previous) != credentialLocation(&metadata) {
			_ = s.deleteCredential(&metadata)
		}
		return fmt.Errorf("write OAuth session metadata: %w", err)
	}
	if previous != nil && credentialLocation(previous) != credentialLocation(&metadata) {
		_ = s.deleteCredential(previous)
	}
	return nil
}

// CheckKeyring stores and removes a throwaway secret, so a login without an OS
// credential store fails before the user approves it in the browser.
func (s *Store) CheckKeyring() error {
	if err := s.keyring.Set(keyringService, "probe", "probe"); err != nil {
		return fmt.Errorf("store OAuth credential in the OS credential store: %w", err)
	}
	_ = s.keyring.Delete(keyringService, "probe")
	return nil
}

func (s *Store) Metadata() (*Metadata, error) {
	metadata := &Metadata{}
	if err := readJSONFile(filepath.Join(s.dir, metadataFile), metadata, false); errors.Is(err, fs.ErrNotExist) {
		return nil, ErrNotLoggedIn
	} else if err != nil {
		return nil, fmt.Errorf("read OAuth session metadata: %w", err)
	}
	return metadata, nil
}

func (s *Store) Load() (*Metadata, *Credential, error) {
	metadata, err := s.Metadata()
	if err != nil {
		return nil, nil, err
	}
	credential, err := s.loadCredential(metadata)
	if err != nil {
		return nil, nil, err
	}
	return metadata, credential, nil
}

func (s *Store) loadCredential(metadata *Metadata) (*Credential, error) {
	credential := &Credential{}
	switch metadata.Storage {
	case storageKeyring:
		secret, err := s.keyring.Get(keyringService, keyringUser(metadata))
		if errors.Is(err, keyring.ErrNotFound) {
			return nil, ErrNotLoggedIn
		}
		if err != nil {
			return nil, fmt.Errorf("read OAuth credential from the OS credential store: %w", err)
		}
		if err := json.Unmarshal([]byte(secret), credential); err != nil {
			return nil, errors.New("stored OAuth credential is invalid")
		}
	case storageFile:
		if err := readJSONFile(s.credentialPath(metadata), credential, true); errors.Is(err, fs.ErrNotExist) {
			return nil, ErrNotLoggedIn
		} else if err != nil {
			return nil, fmt.Errorf("read OAuth credential file: %w", err)
		}
	default:
		return nil, errors.New("stored OAuth credential has an unknown storage type")
	}
	if credential.AccessToken == "" || credential.RefreshToken == "" {
		return nil, errors.New("stored OAuth credential is incomplete")
	}
	return credential, nil
}

func (s *Store) Delete(metadata *Metadata) error {
	if metadata == nil {
		loaded, err := s.Metadata()
		if errors.Is(err, ErrNotLoggedIn) {
			return nil
		}
		if err != nil {
			return err
		}
		metadata = loaded
	}
	secretErr := s.deleteCredential(metadata)
	metadataErr := os.Remove(filepath.Join(s.dir, metadataFile))
	if errors.Is(metadataErr, fs.ErrNotExist) {
		metadataErr = nil
	}
	return errors.Join(secretErr, metadataErr)
}

func configDir() (string, error) {
	if dir := os.Getenv("INNGEST_CONFIG_DIR"); dir != "" {
		return dir, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("find home directory: %w", err)
	}
	return filepath.Join(home, ".config", "inngest"), nil
}

func keyringUser(metadata *Metadata) string {
	return "oauth:" + credentialID(metadata)
}

func credentialID(metadata *Metadata) string {
	// keep sessions for different api hosts separate
	hash := sha256.Sum256([]byte(metadata.Resource + "\x00" + metadata.SessionID))
	return hex.EncodeToString(hash[:8])
}

func credentialLocation(metadata *Metadata) string {
	return metadata.Storage + ":" + credentialID(metadata)
}

func (s *Store) credentialPath(metadata *Metadata) string {
	return filepath.Join(s.dir, "oauth-credentials-"+credentialID(metadata)+".json")
}

func (s *Store) refreshLockPath() string {
	return filepath.Join(s.dir, refreshLockFile)
}

func (s *Store) deleteCredential(metadata *Metadata) error {
	switch metadata.Storage {
	case storageKeyring:
		err := s.keyring.Delete(keyringService, keyringUser(metadata))
		if errors.Is(err, keyring.ErrNotFound) {
			return nil
		}
		return err
	case storageFile:
		err := os.Remove(s.credentialPath(metadata))
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	default:
		return nil
	}
}

func writeJSONFile(path string, value any, mode fs.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	encoded, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".inngest-auth-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	if err := tmp.Chmod(mode); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(encoded); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	// rename keeps readers from seeing a partial file
	return os.Rename(tmpPath, path)
}

func readJSONFile(path string, value any, requirePrivate bool) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	if requirePrivate && runtime.GOOS != "windows" && info.Mode().Perm()&0o077 != 0 {
		return errors.New("credential file permissions must be 0600")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, value)
}
