package gitx

import (
	"context"
	"strings"
)

// TreeOID resolves rev to its root git tree OID (`rev^{tree}`).
func (r *Repo) TreeOID(ctx context.Context, rev string) (string, error) {
	out, err := r.run(ctx, "rev-parse", "--verify", "--end-of-options", rev+"^{tree}")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}
