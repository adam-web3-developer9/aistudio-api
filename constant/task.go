package constant

type TaskPlatform string

const H3PricePerSecond = 0.10
const H3BillingExpr = `tier("base", u("seconds") * 0.10)`
const StudioASRModel = "qwen3-asr-0.6b"
const StudioASRRoute = "/audio/transcription-jobs"
const StudioASRJobsPath = "/v1/asr/jobs"
const StudioStorageModel = "studio-storage"
const StudioStorageUploadsRoute = "/storage/uploads"
const StudioStorageRenewRoute = "/storage/objects/renew"
const StudioStorageUpstreamPrefix = "/v1/storage"
const StudioStorageBillingExpr = `u("purpose") == "share" ? (u("retention_days") == "30" ? tier("share_30d", u("gb") * 0.75) : (u("retention_days") == "15" ? tier("share_15d", u("gb") * 0.55) : tier("share_7d", u("gb") * 0.40))) : (u("purpose") == "renew" ? (u("retention_days") == "30" ? tier("renew_30d", u("gb") * 0.30) : (u("retention_days") == "15" ? tier("renew_15d", u("gb") * 0.225) : tier("renew_7d", u("gb") * 0.175))) : (u("retention_days") == "30" ? tier("ref_30d", u("gb") * 0.60) : (u("retention_days") == "15" ? tier("ref_15d", u("gb") * 0.45) : tier("ref_7d", u("gb") * 0.35))))`

const (
	TaskPlatformSuno       TaskPlatform = "suno"
	TaskPlatformMidjourney              = "mj"
	TaskPlatformImage                   = "image"
	TaskPlatformH3Studio                = "h3studio"
)

const (
	TaskActionImageToVideo     = "image_to_video"
	TaskActionTextToVideo      = "text_to_video"
	TaskActionFirstTailToVideo = "first_tail_to_video"
	TaskActionReferenceToVideo = "reference_to_video"
	TaskActionRemix            = "remix"
	TaskActionTranscription    = "transcription"
)

var legacyTaskActionAliases = map[string]string{
	"generate":          TaskActionImageToVideo,
	"textGenerate":      TaskActionTextToVideo,
	"firstTailGenerate": TaskActionFirstTailToVideo,
	"referenceGenerate": TaskActionReferenceToVideo,
	"remixGenerate":     TaskActionRemix,
}

// TaskPluginEnabled is the master switch for the whole task-plugin system.
// When disabled, factory and override plugins both stop serving.
var TaskPluginEnabled = true

// NormalizeTaskAction maps persisted legacy action names to the canonical task
// action vocabulary. Unknown platform-specific actions pass through unchanged.
func NormalizeTaskAction(action string) string {
	if canonical, ok := legacyTaskActionAliases[action]; ok {
		return canonical
	}
	return action
}
