//go:build !embed

package scanner

type embedState struct{}

func (s *Scanner) SetEmbedConfig(modelPath string) {}

func (s *Scanner) triggerEmbed() {}
