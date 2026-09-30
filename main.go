package main

import (
	"bytes"
	"database/sql"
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

// ساختار دریافت جزییات از Groq جهت تشخیص سکوت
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

type Member struct {
	UserID int64
	Name   string
}

var (
	db         *sql.DB
	bot        *tgbotapi.BotAPI
	httpClient = &http.Client{Timeout: 60 * time.Second} // تایم‌اوت مناسب برای ویس‌های ۲ دقیقه‌ای
)

func main() {
	botToken := os.Getenv("TELEGRAM_BOT_TOKEN")
	dbURL := os.Getenv("DATABASE_URL")
	groqKey := os.Getenv("GROQ_API_KEY")

	if botToken == "" || dbURL == "" || groqKey == "" {
		log.Fatal("لطفاً مقادیر TELEGRAM_BOT_TOKEN ،DATABASE_URL و GROQ_API_KEY را تنظیم کنید.")
	}

	// ۱. اتصال به پایگاه داده Neon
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

	// ۲. راه‌اندازی ربات تلگرام
	bot, err = tgbotapi.NewBotAPI(botToken)
	if err != nil {
		log.Fatalf("خطا در راه‌اندازی ربات: %v", err)
	}
	log.Printf("ربات با نام کاربری @%s فعال شد", bot.Self.UserName)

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

// ساخت جدول اعضا در صورت عدم وجود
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

	// پردازش متن مستقیم
	if msg.Text != "" {
		checkTextForGossip(msg, msg.Text)
		return
	}

	// پردازش ویس (پوشش ۲ ثانیه تا ۱۲۰ ثانیه)
	if msg.Voice != nil {
		duration := msg.Voice.Duration
		if duration < 2 {
			return // ویس‌های زیر ۲ ثانیه اغلب پیام اشتباه یا تپ هستند
		}
		if duration > 125 {
			reply(msg, "⚠️ ویس بیش از حد طولانی است (حداکثر ۲ دقیقه پشتیبانی می‌شود).")
			return
		}

		// دریافت آدرس فایل از تلگرام
		fileURL, err := bot.GetFileDirectURL(msg.Voice.FileID)
		if err != nil {
			log.Printf("خطا در دریافت لینک ویس: %v", err)
			return
		}

		// دانلود در رم
		audioBytes, err := downloadFile(fileURL)
		if err != nil {
			log.Printf("خطا در دانلود ویس: %v", err)
			return
		}

		// تبدیل ویس به متن از طریق گرواک با مهار توهم سکوت
		transcript, isSilent, err := transcribeVoiceGroq(audioBytes, groqKey)
		if err != nil {
			log.Printf("خطای پردازش صوت در Groq: %v", err)
			return
		}

		// اگر ویس سکوت یا نویز تشخیص داده شد، بدون هیچ واکنشی خارج شود
		if isSilent || strings.TrimSpace(transcript) == "" {
			return
		}

		checkVoiceForGossip(msg, transcript)
	}
}

// ارسال وویس به گرواک با بررسی no_speech_prob جهت ریشه‌کن کردن توهمات سکوت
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

	// پرامپت خنثی فقط برای سبک محاوره و بدون نام بردن از افراد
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

	// اعتبارسنجی سگمنت‌ها جهت حذف صدای سکوت، فوت و نویز
	var cleanParts []string
	isTotalSilence := true

	for _, seg := range groqResp.Segments {
		// اگر احتمال نبود گفتار بالاتر از ۵۵ درصد بود، سکوت در نظر گرفته می‌شود
		if seg.NoSpeechProb > 0.55 {
			continue
		}
		// اگر اطمینان مدل خیلی ضعیف بود یا در لوپ توهم افتاده بود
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

// بررسی اسامی در متن
func checkTextForGossip(msg *tgbotapi.Message, text string) {
	members := getMembers(msg.Chat.ID)
	for _, m := range members {
		// اگر گوینده خودش اسم خودش را گفت تگ نشود
		if m.UserID == msg.From.ID {
			continue
		}

		if ContainsName(text, m.Name) {
			mention := fmt.Sprintf("<a href=\"tg://user?id=%d\">%s</a>", m.UserID, html.EscapeString(m.Name))
			alert := fmt.Sprintf("👀 پشت سر %s حرف نزنید، خودش اومد!", mention)
			reply(msg, alert)
			break
		}
	}
}

// بررسی اسامی در وویس
func checkVoiceForGossip(msg *tgbotapi.Message, transcript string) {
	members := getMembers(msg.Chat.ID)
	for _, m := range members {
		if m.UserID == msg.From.ID {
			continue
		}

		if ContainsName(transcript, m.Name) {
			mention := fmt.Sprintf("<a href=\"tg://user?id=%d\">%s</a>", m.UserID, html.EscapeString(m.Name))
			alert := fmt.Sprintf("👀 پشت سر %s غیبت نکنید!\n\n🎙 <b>بخشی از صحبت ویس:</b>\n«%s»", mention, html.EscapeString(transcript))
			reply(msg, alert)
			break
		}
	}
}

// یکدست‌سازی رسم‌الخط و حذف کاراکترهای مزاحم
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
		// حذف اعراب (فتحه، ضمه، کسره و تنوین‌ها)
		if r >= 0x064B && r <= 0x065F {
			continue
		}
		// تبدیل نشانه‌های نگارشی به فاصله
		if unicode.IsPunct(r) || unicode.IsSymbol(r) {
			b.WriteRune(' ')
			continue
		}
		b.WriteRune(unicode.ToLower(r))
	}

	return strings.Join(strings.Fields(b.String()), " ")
}

// بررسی وجود نام با تطبیق دقیق کلمات و پسوندهای عامیانه فارسی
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

	// نام‌های چندبخشی (مثل امیر حسین)
	if len(nameWords) > 1 {
		return strings.Contains(" "+normText+" ", " "+normName+" ")
	}

	target := nameWords[0]
	words := strings.Fields(normText)

	// پسوندهای متصل عامیانه در محاوره فارسی
	suffixes := []string{"رو", "و", "شون", "ها", "تون", "مون", "ی"}

	for _, w := range words {
		if w == target {
			return true
		}
		// بررسی پسوندها (مانند «علی‌رو»، «ساراشون»)
		for _, sfx := range suffixes {
			if strings.HasSuffix(w, sfx) && strings.TrimSuffix(w, sfx) == target {
				return true
			}
		}
		// بررسی پیشوندها (مانند «به‌علی»، «با‌سارا»)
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
