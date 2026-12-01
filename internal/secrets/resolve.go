package secrets

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"strings"

	"github.com/ang-ee/angee-operator/internal/manifest"

	"github.com/ang-ee/angee-operator/internal/logctx"
)

type EnvLookup func(string) (string, bool)

func ResolveDeclarations(ctx context.Context, backend Backend, declarations map[string]manifest.Secret, lookup EnvLookup) (map[string]string, error) {
	return resolveDeclarations(ctx, backend, declarations, lookup, true)
}

// ReadDeclarations reads original declared key material without imports,
// generation or persistence. Recovery must fail when original secrets are absent.
func ReadDeclarations(ctx context.Context, backend Backend, declarations map[string]manifest.Secret) (map[string]string, error) {
	return resolveDeclarations(ctx, backend, declarations, nil, false)
}

func resolveDeclarations(ctx context.Context, backend Backend, declarations map[string]manifest.Secret, lookup EnvLookup, materialize bool) (map[string]string, error) {
	if lookup == nil {
		lookup = func(string) (string, bool) { return "", false }
	}
	resolved := make(map[string]string, len(declarations))
	for name, spec := range declarations {
		value, ok, err := backend.Get(ctx, name)
		if err != nil {
			return nil, fmt.Errorf("get secret %q: %w", name, err)
		}
		if !ok && !materialize && (spec.Import != "" || spec.Generated || spec.Required) {
			return nil, fmt.Errorf("original secret %q is missing; recovery never generates or imports replacement keys", name)
		}
		if !ok && spec.Import != "" {
			importValue, err := importSecret(spec.Import, lookup)
			if err != nil {
				return nil, fmt.Errorf("import secret %q: %w", name, err)
			}
			value = importValue
			ok = true
			if err := backend.Set(ctx, name, value); err != nil {
				return nil, fmt.Errorf("persist imported secret %q: %w", name, err)
			}
		}
		if !ok && spec.Generated {
			length := spec.Length
			if length == 0 {
				length = 32
			}
			generated, err := Generate(length)
			if err != nil {
				return nil, fmt.Errorf("generate secret %q: %w", name, err)
			}
			value = generated
			ok = true
			if err := backend.Set(ctx, name, value); err != nil {
				return nil, fmt.Errorf("persist generated secret %q: %w", name, err)
			}
		}
		if !ok && spec.Required {
			return nil, fmt.Errorf("required secret %q is missing", name)
		}
		if ok {
			resolved[name] = value
			// Every resolved value is masked in diagnostic output from here on.
			logctx.RegisterSecrets(value)
		}
	}
	return resolved, nil
}

func Generate(length int) (string, error) {
	if length < 1 {
		return "", fmt.Errorf("secret length must be positive")
	}
	raw := make([]byte, length)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	encoded := base64.RawURLEncoding.EncodeToString(raw)
	if len(encoded) < length {
		return Generate(length)
	}
	return encoded[:length], nil
}

// importSecret reads the value an `import` names. The value is persisted and
// reused from then on, so an empty one, as pressing Enter at a `read -rs`
// prompt leaves, is refused like an unset one rather than stored for good.
func importSecret(ref string, lookup EnvLookup) (string, error) {
	prefix, key, ok := strings.Cut(ref, ":")
	if !ok || prefix != "env" || key == "" {
		return "", fmt.Errorf("unsupported import reference %q", ref)
	}
	value, ok := lookup(key)
	if !ok {
		return "", fmt.Errorf("environment variable %q is not set", key)
	}
	if value == "" {
		return "", fmt.Errorf("environment variable %q is empty; set it to the secret's value", key)
	}
	return value, nil
}
