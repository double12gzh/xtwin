package telegram

import "encoding/json"

const (
	defaultAPIBase        = "https://api.telegram.org"
	defaultTokenEnv       = "TELEGRAM_BOT_TOKEN" //nolint:gosec // G101: environment variable name, not a secret
	defaultPollTimeoutSec = 30
	maxMessageRunes       = 4000
	callbackPrefix        = "xtwin:"
	menuCallbackPrefix    = "mnu:"
)

type apiResponse struct {
	OK          bool            `json:"ok"`
	Result      json.RawMessage `json:"result,omitempty"`
	ErrorCode   int             `json:"error_code,omitempty"`
	Description string          `json:"description,omitempty"`
}

type tgUser struct {
	ID        int64  `json:"id"`
	IsBot     bool   `json:"is_bot"`
	FirstName string `json:"first_name"`
	LastName  string `json:"last_name,omitempty"`
	Username  string `json:"username,omitempty"`
}

type tgChat struct {
	ID    int64  `json:"id"`
	Type  string `json:"type"` // private | group | supergroup | channel
	Title string `json:"title,omitempty"`
}

type tgPhotoSize struct {
	FileID       string `json:"file_id"`
	FileUniqueID string `json:"file_unique_id,omitempty"`
	Width        int    `json:"width"`
	Height       int    `json:"height"`
	FileSize     int64  `json:"file_size,omitempty"`
}

type tgFile struct {
	FileID   string `json:"file_id"`
	FileSize int64  `json:"file_size,omitempty"`
	FilePath string `json:"file_path,omitempty"`
}

type tgMessage struct {
	MessageID       int64         `json:"message_id"`
	MessageThreadID int64         `json:"message_thread_id,omitempty"`
	From            *tgUser       `json:"from,omitempty"`
	Chat            tgChat        `json:"chat"`
	Date            int64         `json:"date"`
	ReplyToMessage  *tgMessage    `json:"reply_to_message,omitempty"`
	Text            string        `json:"text,omitempty"`
	Caption         string        `json:"caption,omitempty"`
	Photo           []tgPhotoSize `json:"photo,omitempty"`
}

type tgCallbackQuery struct {
	ID      string     `json:"id"`
	From    tgUser     `json:"from"`
	Message *tgMessage `json:"message,omitempty"`
	Data    string     `json:"data,omitempty"`
}

type tgUpdate struct {
	UpdateID      int64            `json:"update_id"`
	Message       *tgMessage       `json:"message,omitempty"`
	CallbackQuery *tgCallbackQuery `json:"callback_query,omitempty"`
}

type tgInlineButton struct {
	Text         string `json:"text"`
	CallbackData string `json:"callback_data"`
}

type tgInlineMarkup struct {
	InlineKeyboard [][]tgInlineButton `json:"inline_keyboard"`
}

type tgBotCommand struct {
	Command     string `json:"command"`
	Description string `json:"description"`
}

type tgMenuButtonSpec struct {
	Label   string         `json:"label"`
	Action  string         `json:"action"`
	Primary bool           `json:"primary,omitempty"`
	Context map[string]any `json:"context,omitempty"`
}
