
package main

import (
	"bytes"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"log"
	"mime/multipart"
	"net/http"
	"os"
	"strings"
	"time"
	"unicode"

	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"
	_ "github.com/lib/pq"
)

// ساختار دریافت جزییات ویس از Groq
type GroqSegment struct {
	ID               int     `json:"id"`
	Text             string  `json:"text"`
	NoSpeechProb     float64 `json:"no_speech_prob"`
	AvgLogprob       float64 `json:"avg_logprob"`
	CompressionRatio float64 `json:"compression_ratio"`
}

type GroqVerboseResponse struct {
	Text     string        `json:"text"`
	Segments []GroqSegment `json:"segments"`
}

// ساختار پاسخ مدل Vision گرواک
type GroqVisionResponse struct {
	Choices []struct {
		Message struct {
			Content string `json:"content"`
		} `json:"message"`
	} `json:"choices"`
}

type Member struct {
	UserID int64
	Name   string
}

var (
	db         *sql.DB
	bot        *tgbotapi.BotAPI
	httpClient = &http.Client{Timeout: 60 * time.Second}
)

func main() {
	botToken := os.Getenv("TELEGRAM_BOT_TOKEN")
	dbURL := os.Getenv("DATABASE_URL")
	groqKey := os.Getenv("GROQ_API_KEY")

	if botToken == "" || dbURL == "" || groqKey == "" {
		log.Fatal("لطفاً مقادیر TELEGRAM_BOT_TOKEN ،DATABASE_URL و GROQ_API_KEY را در تنظیمات وارد کنید.")
	}

	var err error
	db, err = sql.Open("postgres", dbURL)
	if err != nil {
		log.Fatalf("خطا در اتصال به دیتابیس: %v", err)
	}
	defer db.Close()

	if err = db.Ping(); err != nil {
		log.Fatalf("دیتابیس در دسترس نیست: %v", err)
	}

	initDB()

	bot, err = tgbotapi.NewBotAPI(botToken)
	if err != nil {
		log.Fatalf("خطا در راه‌اندازی ربات: %v", err)
	}
	log.Printf("ربات با نام کاربری @%s فعال شد", bot.Self.UserName)

	// روشن کردن سرور ساده برای اینکه Render بفهمد ربات بالا آمده است
	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}
	go func() {
		http.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("OK"))
		})
		log.Printf("سرور روی پورت %s روشن شد", port)
		if err := http.ListenAndServe(":"+port, nil); err != nil {
			log.Printf("خطا در سرور: %v", err)
		}
	}()

	u := tgbotapi.NewUpdate(0)
	u.Timeout = 60

	updates := bot.GetUpdatesChan(u)

	for update := range updates {
		if update.Message == nil {
			continue
		}
		go handleMessage(update.Message, groqKey)
	}
}

func initDB() {
	query := `
	CREATE TABLE IF NOT EXISTS members (
		chat_id BIGINT NOT NULL,
		user_id BIGINT NOT NULL,
		name VARCHAR(255) NOT NULL,
		PRIMARY KEY (chat_id, user_id)
	);`
	_, err := db.Exec(query)
	if err != nil {
		log.Fatalf("خطا در ساخت جدول دیتابیس: %v", err)
	}
}

func handleMessage(msg *tgbotapi.Message, groqKey string) {
	// دستورات ثبت نام
	if msg.IsCommand() {
		switch msg.Command() {
		case "register", "sabt":
			args := strings.TrimSpace(msg.CommandArguments())
			if args == "" {
				reply(msg, "لطفاً نام خود را بعد از دستور وارد کنید.\nمثال: <code>/register علی</code>")
				return
			}
			registerMember(msg.Chat.ID, msg.From.ID, args)
			reply(msg, fmt.Sprintf("نام «%s» با موفقیت برای شما ثبت شد.", html.EscapeString(args)))
			return

		case "del", "unregister":
			deleteMember(msg.Chat.ID, msg.From.ID)
			reply(msg, "نام شما از لیست ضدغیبت این گروه حذف شد.")
			return

		case "list":
			members := getMembers(msg.Chat.ID)
			if len(members) == 0 {
				reply(msg, "هیچ عضوی در این گروه ثبت نشده است.")
				return
			}
			text := "📋 <b>اعضای ثبت‌شده در سیستم ضدغیبت:</b>\n"
			for _, m := range members {
				text += fmt.Sprintf("• %s\n", html.EscapeString(m.Name))
			}
			reply(msg, text)
			return
		}
	}

	// ۱. بررسی پیام متنی مستقیم
	if msg.Text != "" {
		checkTextForGossip(msg, msg.Text, "text")
		return
	}

	// ۲. بررسی عکس و اسکرین‌شات چت (OCR هوشمند)
	if msg.Photo != nil && len(msg.Photo) > 0 {
		// اگر عکس همراه با متن (Caption) بود، ابتدا کپشن بررسی شود
		if msg.Caption != "" {
			if checkTextForGossip(msg, msg.Caption, "caption") {
				return
			}
		}

		// دریافت باکیفیت‌ترین سایز تصویر
		largestPhoto := msg.Photo[len(msg.Photo)-1]
		fileURL, err := bot.GetFileDirectURL(largestPhoto.FileID)
		if err != nil {
			log.Printf("خطا در دریافت لینک عکس: %v", err)
			return
		}

		imgBytes, err := downloadFile(fileURL)
		if err != nil {
			log.Printf("خطا در دانلود عکس: %v", err)
			return
		}

		extractedText, err := extractTextFromImageGroq(imgBytes, groqKey)
		if err != nil {
			log.Printf("خطا در پردازش تصویر با Groq Vision: %v", err)
			return
		}

		if strings.TrimSpace(extractedText) != "" {
			checkTextForGossip(msg, extractedText, "image")
		}
		return
	}

	// ۳. بررسی ویس (پشتیبانی ۲ تا ۱۲۰ ثانیه + مهار سکوت)
	if msg.Voice != nil {
		duration := msg.Voice.Duration
		if duration < 2 {
			return
		}
		if duration > 125 {
			reply(msg, "⚠️ ویس بیش از حد طولانی است (حداکثر ۲ دقیقه پشتیبانی می‌شود).")
			return
		}

		fileURL, err := bot.GetFileDirectURL(msg.Voice.FileID)
		if err != nil {
			log.Printf("خطا در دریافت لینک ویس: %v", err)
			return
		}

		audioBytes, err := downloadFile(fileURL)
		if err != nil {
			log.Printf("خطا در دانلود ویس: %v", err)
			return
		}

		transcript, isSilent, err := transcribeVoiceGroq(audioBytes, groqKey)
		if err != nil {
			log.Printf("خطای پردازش صوت در Groq: %v", err)
			return
		}

		if isSilent || strings.TrimSpace(transcript) == "" {
			return
		}

		checkTextForGossip(msg, transcript, "voice")
	}
}

// استخراج متن فارسی عکس و اسکرین‌شات با مدل Vision
func extractTextFromImageGroq(imgBytes []byte, apiKey string) (string, error) {
	base64Image := base64.StdEncoding.EncodeToString(imgBytes)
	dataURI := fmt.Sprintf("data:image/jpeg;base64,%s", base64Image)

	payload := map[string]interface{}{
		"model": "llama-3.2-11b-vision-preview",
		"messages": []map[string]interface{}{
			{
				"role": "user",
				"content": []map[string]interface{}{
					{
						"type": "text",
						"text": "تمام متن‌ها، پیام‌ها و کلمات موجود در این تصویر را دقیقاً و مو به مو به زبان فارسی و انگلیسی بنویس. فقط خود متن استخراج شده را بدون هیچ مقدمه یا توضیحی برگردان.",
					},
					{
						"type": "image_url",
						"image_url": map[string]string{
							"url": dataURI,
						},
					},
				},
			},
		},
		"temperature": 0.1,
	}

	jsonData, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}

	req, err := http.NewRequest("POST", "https://api.groq.com/openai/v1/chat/completions", bytes.NewBuffer(jsonData))
	if err != nil {
		return "", err
	}

	req.Header.Set("Authorization", "Bearer "+apiKey)
	req.Header.Set("Content-Type", "application/json")

	resp, err := httpClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		respBody, _ := io.ReadAll(resp.Body)
		return "", fmt.Errorf("کد خطای Vision: %d - %s", resp.StatusCode, string(respBody))
	}

	var visionResp GroqVisionResponse
	if err := json.NewDecoder(resp.Body).Decode(&visionResp); err != nil {
		return "", err
	}

	if len(visionResp.Choices) > 0 {
		return visionResp.Choices[0].Message.Content, nil
	}

	return "", nil
}

// پردازش ویس تلگرام
func transcribeVoiceGroq(audioData []byte, apiKey string) (string, bool, error) {
	body := &bytes.Buffer{}
	writer := multipart.NewWriter(body)

	part, err := writer.CreateFormFile("file", "voice.oga")
	if err != nil {
		return "", false, err
	}
	if _, err = part.Write(audioData); err != nil {
		return "", false, err
	}

	_ = writer.WriteField("model", "whisper-large-v3")
	_ = writer.WriteField("language", "fa")
	_ = writer.WriteField("response_format", "verbose_json")
	_ = writer.WriteField("temperature", "0.0")
	_ = writer.WriteField("prompt", "مکالمه دوستانه به زبان فارسی.")

	if err := writer.Close(); err != nil {
		return "", false, err
	}

	req, err := http.NewRequest("POST", "https://api.groq.com/openai/v1/audio/transcriptions", body)
	if err != nil {
		return "", false, err
	}

	req.Header.Set("Authorization", "Bearer "+apiKey)
	req.Header.Set("Content-Type", writer.FormDataContentType())

	resp, err := httpClient.Do(req)
	if err != nil {
		return "", false, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		respBody, _ := io.ReadAll(resp.Body)
		return "", false, fmt.Errorf("کد خطا %d: %s", resp.StatusCode, string(respBody))
	}

	var groqResp GroqVerboseResponse
	if err := json.NewDecoder(resp.Body).Decode(&groqResp); err != nil {
		return "", false, err
	}

	var cleanParts []string
	isTotalSilence := true

	for _, seg := range groqResp.Segments {
		if seg.NoSpeechProb > 0.55 {
			continue
		}
		if seg.AvgLogprob < -1.1 || seg.CompressionRatio > 2.4 {
			continue
		}

		txt := strings.TrimSpace(seg.Text)
		if txt != "" {
			isTotalSilence = false
			cleanParts = append(cleanParts, txt)
		}
	}

	if isTotalSilence || len(cleanParts) == 0 {
		return "", true, nil
	}

	return strings.Join(cleanParts, " "), false, nil
}

// بررسی مشترک غیبت در متن، ویس و اسکرین‌شات
func checkTextForGossip(msg *tgbotapi.Message, content string, sourceType string) bool {
	members := getMembers(msg.Chat.ID)
	for _, m := range members {
		if m.UserID == msg.From.ID {
			continue
		}

		if ContainsName(content, m.Name) {
			mention := fmt.Sprintf("<a href=\"tg://user?id=%d\">%s</a>", m.UserID, html.EscapeString(m.Name))
			var alert string

			switch sourceType {
			case "image":
				alert = fmt.Sprintf("📸 پشت سر %s توی این اسکرین‌شات حرف زدید؟ خودش اومد!", mention)
			case "voice":
				alert = fmt.Sprintf("👀 پشت سر %s غیبت نکنید!\n\n🎙 <b>بخشی از صحبت ویس:</b>\n«%s»", mention, html.EscapeString(content))
			default:
				alert = fmt.Sprintf("👀 پشت سر %s حرف نزنید، خودش اومد!", mention)
			}

			reply(msg, alert)
			return true
		}
	}
	return false
}

// یکدست‌سازی متن و حذف کاراکترهای عربی/فاصله‌ها
func NormalizePersian(text string) string {
	replacer := strings.NewReplacer(
		"ي", "ی",
		"ك", "ک",
		"ة", "ه",
		"ؤ", "و",
		"إ", "ا",
		"أ", "ا",
		"آ", "ا",
		"\u200c", " ",
		"‌", " ",
	)
	text = replacer.Replace(text)

	var b strings.Builder
	for _, r := range text {
		if r >= 0x064B && r <= 0x065F {
			continue
		}
		if unicode.IsPunct(r) || unicode.IsSymbol(r) {
			b.WriteRune(' ')
			continue
		}
		b.WriteRune(unicode.ToLower(r))
	}

	return strings.Join(strings.Fields(b.String()), " ")
}

// تطبیق نام و در نظر گرفتن پسوند و پیشوندها
func ContainsName(fullText, memberName string) bool {
	normText := NormalizePersian(fullText)
	normName := NormalizePersian(memberName)

	if normText == "" || normName == "" {
		return false
	}

	nameWords := strings.Fields(normName)
	if len(nameWords) == 0 {
		return false
	}

	if len(nameWords) > 1 {
		return strings.Contains(" "+normText+" ", " "+normName+" ")
	}

	target := nameWords[0]
	words := strings.Fields(normText)
	suffixes := []string{"رو", "و", "شون", "ها", "تون", "مون", "ی"}

	for _, w := range words {
		if w == target {
			return true
		}
		for _, sfx := range suffixes {
			if strings.HasSuffix(w, sfx) && strings.TrimSuffix(w, sfx) == target {
				return true
			}
		}
		if strings.HasPrefix(w, "به") && strings.TrimPrefix(w, "به") == target {
			return true
		}
		if strings.HasPrefix(w, "با") && strings.TrimPrefix(w, "با") == target {
			return true
		}
	}

	return false
}

func downloadFile(url string) ([]byte, error) {
	resp, err := httpClient.Get(url)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	return io.ReadAll(resp.Body)
}

func reply(msg *tgbotapi.Message, text string) {
	newMsg := tgbotapi.NewMessage(msg.Chat.ID, text)
	newMsg.ReplyToMessageID = msg.MessageID
	newMsg.ParseMode = tgbotapi.ModeHTML
	_, _ = bot.Send(newMsg)
}

func registerMember(chatID, userID int64, name string) {
	query := `
	INSERT INTO members (chat_id, user_id, name)
	VALUES ($1, $2, $3)
	ON CONFLICT (chat_id, user_id) DO UPDATE SET name = $3;`
	_, _ = db.Exec(query, chatID, userID, name)
}

func deleteMember(chatID, userID int64) {
	query := `DELETE FROM members WHERE chat_id = $1 AND user_id = $2;`
	_, _ = db.Exec(query, chatID, userID)
}

func getMembers(chatID int64) []Member {
	query := `SELECT user_id, name FROM members WHERE chat_id = $1;`
	rows, err := db.Query(query, chatID)
	if err != nil {
		return nil
	}
	defer rows.Close()

	var list []Member
	for rows.Next() {
		var m Member
		if err := rows.Scan(&m.UserID, &m.Name); err == nil {
			list = append(list, m)
		}
	}
	return list
}
