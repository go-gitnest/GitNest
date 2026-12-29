package app

import "crypto/sha256"

func webhookSecretKey(configured, dataDir string) [32]byte {
	if configured != "" {
		return sha256.Sum256([]byte(configured))
	}
	return sha256.Sum256([]byte("gitnest-webhooks:" + dataDir))
}
