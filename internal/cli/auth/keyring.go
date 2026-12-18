package auth

import (
	"fmt"

	"github.com/zalando/go-keyring"
)

const (
	keyring_service_name = "synthient"
	keyring_key_name     = "token"
)

// ReadKeyring returns the API key stored in the system keyring. An entry that
// holds an empty string (left behind by older versions of `auth --logout`) is
// reported as keyring.ErrNotFound.
func ReadKeyring() (string, error) {
	keyringKey, err := keyring.Get(keyring_service_name, keyring_key_name)
	if err != nil {
		return "", fmt.Errorf("getting api key from keyring: %w", err)
	}
	if keyringKey == "" {
		return "", fmt.Errorf("getting api key from keyring: %w", keyring.ErrNotFound)
	}
	return keyringKey, nil
}

func StoreApiKey(key string) error {
	err := keyring.Set(keyring_service_name, keyring_key_name, key)
	if err != nil {
		return fmt.Errorf("writing api key to keyring: %w", err)
	}
	return nil
}

// DeleteApiKey removes the API key from the system keyring. The returned error
// wraps keyring.ErrNotFound when no entry exists.
func DeleteApiKey() error {
	err := keyring.Delete(keyring_service_name, keyring_key_name)
	if err != nil {
		return fmt.Errorf("deleting api key from keyring: %w", err)
	}
	return nil
}
