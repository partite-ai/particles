package runtime

import (
	"encoding/json"

	gen "github.com/partite-ai/particles/internal/bindings/particle/runtime/manifest"
)

// manifestFromWIT converts the WIT `particle:runtime/manifest.particle-manifest`
// record into the [Manifest] Go struct. The shape mirrors what the
// runtimes' get-manifest exports construct from the user's particle
// dict / default export.
//
// The typed WIT contract is the authoritative cross-language source
// of truth; the Manifest struct's JSON tags then carry the same shape
// forward into manifest.json. Lists always convert to non-nil slices
// and maps, so manifest.json shows `[]` and `{}` rather than null.
func manifestFromWIT(w gen.ParticleManifest) *Manifest {
	// `runtime` is intentionally absent from the WIT record — the
	// build pipeline owns that field and writes it into manifest.json
	// after this conversion runs (see internal/build).
	m := &Manifest{
		Name:         w.Name,
		Description:  w.Description,
		Version:      w.Version,
		Capabilities: capabilitiesFromWIT(w.Capabilities),
		Credentials:  make(map[string]Credential, len(w.Credentials)),
		Tools:        make([]ManifestTool, 0, len(w.Tools)),
	}
	for _, c := range w.Credentials {
		cred := Credential{
			Required: c.Required,
			Hosts:    nonNil(c.Hosts),
			Methods:  make(map[string]CredentialMethod, len(c.Methods)),
		}
		for _, e := range c.Methods {
			method := credentialMethodFromWIT(e.Method)
			method.Description = e.Description
			cred.Methods[e.Name] = method
		}
		m.Credentials[c.Name] = cred
	}
	for _, t := range w.Tools {
		mt := ManifestTool{
			Name:        t.Name,
			Description: t.Description,
			InputSchema: json.RawMessage(t.InputSchemaJson),
		}
		if t.OutputSchemaJson.Some && t.OutputSchemaJson.Val != "" {
			mt.OutputSchema = json.RawMessage(t.OutputSchemaJson.Val)
		}
		m.Tools = append(m.Tools, mt)
	}
	return m
}

func capabilitiesFromWIT(w gen.CapabilitySet) Capabilities {
	out := Capabilities{}
	if w.Http.Some {
		out.HTTP.AllowedHosts = nonNil(w.Http.Val.AllowedHosts)
	}
	if w.Filesystem.Some {
		out.Filesystem = filesystemFromWIT(w.Filesystem.Val)
	}
	if w.Kv.Some {
		out.KV = &KVCapability{Enabled: w.Kv.Val.Enabled}
	}
	return out
}

// filesystemFromWIT converts the WIT `filesystem-capability` record
// (mounts + temp as lists with the map key inlined as `name`, since
// WIT has no map type) into the map-keyed Go shape.
func filesystemFromWIT(w gen.FilesystemCapability) FilesystemCapability {
	fc := FilesystemCapability{}
	if len(w.Mounts) > 0 {
		fc.Mounts = make(map[string]MountDecl, len(w.Mounts))
		for _, d := range w.Mounts {
			decl := MountDecl{
				Description: d.Description,
				Path:        d.Path,
				Required:    d.Required,
			}
			switch d.Access {
			case gen.MountAccessReadonly:
				decl.Access = MountReadOnly
			case gen.MountAccessReadwrite:
				decl.Access = MountReadWrite
			}
			fc.Mounts[d.Name] = decl
		}
	}
	if len(w.Temp) > 0 {
		fc.Temp = make(map[string]TempMountDecl, len(w.Temp))
		for _, d := range w.Temp {
			fc.Temp[d.Name] = TempMountDecl{
				Description: d.Description,
				Path:        d.Path,
				MaxSize:     d.MaxSize,
			}
		}
	}
	return fc
}

// credentialMethodFromWIT converts a credential-method variant —
// basic / oauth2 / apikey / signing-key / raw — with its payload
// unpacked into the matching CredentialMethod.<Kind> sub-struct.
func credentialMethodFromWIT(w gen.CredentialMethod) CredentialMethod {
	var out CredentialMethod
	switch v := w.(type) {
	case gen.CredentialMethodBasic:
		out.Kind = MethodBasic
	case gen.CredentialMethodOauth2:
		out.Kind = MethodOAuth2
		oa := &OAuth2Method{
			AuthorizationURL: v.Value.AuthorizationUrl,
			TokenURL:         v.Value.TokenUrl,
			DeviceAuthURL:    v.Value.DeviceAuthUrl,
			Scopes:           nonNil(v.Value.Scopes),
			Flows:            make([]OAuth2Flow, 0, len(v.Value.Flows)),
		}
		for _, f := range v.Value.Flows {
			switch f {
			case gen.Oauth2FlowAuthorizationCode:
				oa.Flows = append(oa.Flows, OAuth2FlowAuthorizationCode)
			case gen.Oauth2FlowAuthorizationCodePkce:
				oa.Flows = append(oa.Flows, OAuth2FlowAuthorizationCodePKCE)
			case gen.Oauth2FlowDeviceCode:
				oa.Flows = append(oa.Flows, OAuth2FlowDeviceCode)
			}
		}
		out.OAuth2 = oa
	case gen.CredentialMethodApikey:
		out.Kind = MethodAPIKey
		ak := &APIKeyMethod{}
		if v.Value.Location.Some {
			ak.Location = apiKeyLocationFromWIT(v.Value.Location.Val)
		}
		out.APIKey = ak
	case gen.CredentialMethodSigningKey:
		out.Kind = MethodSigningKey
		sk := &SigningKeyMethod{}
		switch v.Value.Algorithm {
		case gen.SigningAlgorithmHmacSha256:
			sk.Algorithm = SigningHMACSHA256
		case gen.SigningAlgorithmHmacSha512:
			sk.Algorithm = SigningHMACSHA512
		}
		out.SigningKey = sk
	case gen.CredentialMethodRaw:
		out.Kind = MethodRaw
	}
	return out
}

func apiKeyLocationFromWIT(w gen.ApikeyLocation) *APIKeyLocation {
	loc := &APIKeyLocation{Name: w.Name.Val, Scheme: w.Scheme.Val}
	switch w.Kind {
	case gen.ApikeyLocationKindHeader:
		loc.Kind = APIKeyLocationHeader
	case gen.ApikeyLocationKindAuthScheme:
		loc.Kind = APIKeyLocationAuthScheme
	case gen.ApikeyLocationKindQueryParam:
		loc.Kind = APIKeyLocationQueryParam
	}
	return loc
}

// nonNil returns s, or an empty slice if s is nil.
func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}
