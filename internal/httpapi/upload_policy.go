package httpapi

import (
	"context"
	"log"

	"notebook/internal/upload"
)

// uploadPolicy reads the live upload policy. A missing row, a database error
// or an unparsable value all fall back to the defaults; the server must keep
// accepting images even when the stored setting is damaged.
func (s *Server) uploadPolicy(ctx context.Context) upload.Policy {
	if s.db == nil {
		return upload.DefaultPolicy()
	}
	raw, ok, err := s.db.Setting(ctx, upload.SettingKey)
	if err != nil {
		log.Printf("httpapi: read upload policy: %v", err)
		return upload.DefaultPolicy()
	}
	if !ok {
		return upload.DefaultPolicy()
	}
	p, err := upload.Decode(raw)
	if err != nil {
		log.Printf("httpapi: upload policy setting is invalid, using defaults: %v", err)
		return upload.DefaultPolicy()
	}
	return p
}

func (s *Server) saveUploadPolicy(ctx context.Context, p upload.Policy) error {
	raw, err := upload.Encode(p)
	if err != nil {
		return err
	}
	return s.db.SetSetting(ctx, upload.SettingKey, raw)
}
