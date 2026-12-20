// SPDX-License-Identifier: AGPL-3.0-or-later
package credential

// Media identifies the input features a native route must preserve.
type Media uint8

const (
	MediaAudio Media = 1 << iota
	MediaVideo
	MediaEnvelope // explicit media_user_message, independent of its content
)
