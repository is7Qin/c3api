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

// SupportsMedia checks transport fidelity, not the model's capabilities or entitlement.
func SupportsMedia(t Type, needs Media) bool {
	if needs == 0 {
		return true
	}
	caps, ok := typeCapsTable[t]
	if !ok { // The zero face is also FaceStaticKey.
		return false
	}
	switch caps.face {
	case FaceStaticKey, FaceCodexBackend:
		return true
	case FaceSIWCPlatform:
		return needs == MediaAudio
	default:
		return false
	}
}
