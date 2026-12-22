// SPDX-License-Identifier: AGPL-3.0-or-later
package credential

// Media identifies the input features a native route must preserve.
type Media uint8

const (
	MediaAudio Media = 1 << iota
	MediaVideo
	MediaEnvelope // explicit media_user_message or audio outside an ordinary nested carrier
)

// SupportsManagedFiles reports eligibility for the dedicated Files namespace.
func SupportsManagedFiles(t Type) bool { return typeCapsTable[t].managedFiles }

// MediaCapabilities describes transport fidelity, not model entitlement.
func (t Type) MediaCapabilities() Media {
	caps, ok := typeCapsTable[t]
	if !ok { // The zero face is also FaceStaticKey.
		return 0
	}
	switch caps.face {
	case FaceStaticKey, FaceCodexBackend:
		return MediaAudio | MediaVideo | MediaEnvelope
	case FaceSIWCPlatform:
		return MediaAudio
	default:
		return 0
	}
}

// SupportsMedia checks a followup against the already selected transport.
func SupportsMedia(t Type, needs Media) bool {
	return needs == 0 || needs&^t.MediaCapabilities() == 0
}
