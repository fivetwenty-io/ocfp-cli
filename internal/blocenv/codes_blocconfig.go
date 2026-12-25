package blocenv

// The codes that the bloc config verbs refuse with. No refusal quotes a
// value the request carries or a line of the config file. None of them ever
// changes once it ships.
const (
	// CodeBlocConfigUnreadable is a bloc whose config the host does not
	// hold, or that ocfp cannot load as it stands, so no edit can be checked.
	CodeBlocConfigUnreadable = "BLOC_CONFIG_UNREADABLE"

	// CodeBlocConfigFieldRefused is a section or a field that the verb does
	// not edit.
	CodeBlocConfigFieldRefused = "BLOC_CONFIG_FIELD_REFUSED"

	// CodeBlocConfigInvalid is a value the field cannot hold, or a config
	// that ocfp refuses to load once it is edited.
	CodeBlocConfigInvalid = "BLOC_CONFIG_INVALID"

	// CodeBlocConfigChanged is a section that changed after the requester
	// read it. The verb wrote nothing.
	CodeBlocConfigChanged = "BLOC_CONFIG_CHANGED"

	// CodeBlocConfigBusy is a config file that another edit holds.
	CodeBlocConfigBusy = "BLOC_CONFIG_BUSY"

	// CodeBlocConfigWriteFailed is a config file that could not be read,
	// edited, or replaced. The file is as it was.
	CodeBlocConfigWriteFailed = "BLOC_CONFIG_WRITE_FAILED"
)
