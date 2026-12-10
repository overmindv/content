package validator

const (
	invalidTypeMessage         = "type must be one of: article, note, summary, theory"
	invalidSlugMessage         = "slug must contain lowercase latin letters, digits and single hyphens"
	invalidFormatMessage       = "format must be one of: markdown, typst"
	missingTitleMessage        = "title is required"
	invalidInlinePhotosMessage = "ovm-photos entries must be canonical attachment UUIDs"
)
