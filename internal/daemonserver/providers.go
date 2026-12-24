package daemonserver

import (
	"go.kenn.io/docbank/internal/config"
)

func LoadProviders() (config.HostedProvidersFile, error) {
	store, err := config.DefaultHostedProviderStore()
	if err != nil {
		return config.HostedProvidersFile{}, err
	}
	return store.Load()
}
