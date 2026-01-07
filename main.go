package main

import (
	"bufio"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"
	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"
)

type TargetChat struct {
	ID     int64
	Silent bool
}

type Config struct {
	TelegramToken     string
	AllowedUsers      []int64
	MqttBroker        string
	MqttTopicsOutput  map[string][]TargetChat
	MqttTopicInput    string
	RateLimitMessages int
	RateLimitWindow   time.Duration
}

type userLimit struct {
	count       int
	windowStart time.Time
}

var (
	bot         *tgbotapi.BotAPI
	mqttClient  mqtt.Client
	config      Config
	rateLimit   = make(map[int64]*userLimit)
	rateLimitMu sync.Mutex
	// Экранирование для предотвращения "проглатывания" скобок и ошибок Markdown
	tgEscaper = strings.NewReplacer(
		"_", "\\_",
		"*", "\\*",
		"[", "\\[",
		"`", "\\`",
	)
)

func main() {
	loadEnv()
	loadConfig()

	if config.TelegramToken == "" {
		log.Fatal("ERROR: TELEGRAM_TOKEN is not set")
	}

	var err error
	bot, err = tgbotapi.NewBotAPI(config.TelegramToken)
	if err != nil {
		log.Panic(err)
	}

	bot.Request(tgbotapi.DeleteWebhookConfig{DropPendingUpdates: true})
	log.Printf("Authorized as %s. Webhook cleared.", bot.Self.UserName)

	opts := mqtt.NewClientOptions().AddBroker(config.MqttBroker)
	if u, p := os.Getenv("MQTT_USER"), os.Getenv("MQTT_PASS"); u != "" {
		opts.SetUsername(u).SetPassword(p)
	}

	opts.SetOnConnectHandler(onConnect)
	mqttClient = mqtt.NewClient(opts)
	if token := mqttClient.Connect(); token.Wait() && token.Error() != nil {
		log.Panic(token.Error())
	}

	u := tgbotapi.NewUpdate(0)
	u.Timeout = 60
	updates := bot.GetUpdatesChan(u)

	for update := range updates {
		if update.Message == nil { continue }
		handleTelegramMessage(update.Message)
	}
}

func onConnect(client mqtt.Client) {
	for topic := range config.MqttTopicsOutput {
		client.Subscribe(topic, 0, onMqttMessage)
		log.Printf("Subscribed to MQTT: %s", topic)
	}
}

func onMqttMessage(client mqtt.Client, msg mqtt.Message) {
	payload := string(msg.Payload())
	topic := msg.Topic()
	log.Printf("MQTT -> TG [%s]", topic)

	isImageUrl := strings.HasPrefix(payload, "http") &&
		(strings.HasSuffix(payload, ".jpg") || strings.HasSuffix(payload, ".png") || strings.HasSuffix(payload, ".jpeg"))

	for pattern, targets := range config.MqttTopicsOutput {
		if matchTopic(pattern, topic) {
			for _, target := range targets {
				if isImageUrl {
					sendAsPhoto(target.ID, payload, topic, target.Silent)
					continue
				}

				// Безопасное тело сообщения
				safePayload := tgEscaper.Replace(payload)
				text := fmt.Sprintf("📌 *Topic:* `%s` \n\n%s", topic, safePayload)

				tgMsg := tgbotapi.NewMessage(target.ID, text)
				tgMsg.ParseMode = "Markdown"
				tgMsg.DisableNotification = target.Silent

				if _, err := bot.Send(tgMsg); err != nil {
					log.Printf("⚠️ Markdown fail for %d, retry plain text: %v", target.ID, err)
					tgMsg.ParseMode = "" 
					bot.Send(tgMsg)
				}
			}
		}
	}
}

func sendAsPhoto(chatID int64, url string, topic string, silent bool) {
	resp, err := http.Get(url)
	if err != nil || resp.StatusCode != http.StatusOK { return }
	defer resp.Body.Close()

	imgData, _ := io.ReadAll(resp.Body)
	file := tgbotapi.FileBytes{Name: "image.jpg", Bytes: imgData}
	photo := tgbotapi.NewPhoto(chatID, file)
	photo.Caption = fmt.Sprintf("📸 Topic: %s", topic)
	photo.DisableNotification = silent
	bot.Send(photo)
}

func handleTelegramMessage(msg *tgbotapi.Message) {
	if !isUserAllowed(msg.From.ID) { return }

	// Базовый топик из конфига (например, "telegram/input")
	baseTopic := strings.TrimSuffix(config.MqttTopicInput, "/#")
	baseTopic = strings.TrimSuffix(baseTopic, "#")
	baseTopic = strings.TrimSuffix(baseTopic, "/")

	finalTopic := baseTopic
	messageText := msg.Text

	// Проверяем наличие префикса (. или /)
	if len(msg.Text) > 1 && (strings.HasPrefix(msg.Text, ".") || strings.HasPrefix(msg.Text, "/")) {
		parts := strings.SplitN(msg.Text, " ", 2)
		if len(parts) == 2 {
			// Вырезаем субтопик (убираем первый символ . или /)
			subTopic := parts[0][1:]
			finalTopic = fmt.Sprintf("%s/%s", baseTopic, subTopic)
			messageText = parts[1]
		}
	}

	token := mqttClient.Publish(finalTopic, 0, false, messageText)
	if token.Wait() && token.Error() != nil {
		bot.Send(tgbotapi.NewMessage(msg.Chat.ID, "❌ MQTT Error"))
	} else {
		// Подтверждение отправки с указанием топика
		res := tgbotapi.NewMessage(msg.Chat.ID, fmt.Sprintf("🚀 *Published to:* `%s` \n📝 *Message:* %s", finalTopic, messageText))
		res.ParseMode = "Markdown"
		res.ReplyToMessageID = msg.MessageID
		bot.Send(res)
	}
}

func matchTopic(pattern, topic string) bool {
	if pattern == topic { return true }
	if strings.HasSuffix(pattern, "#") {
		return strings.HasPrefix(topic, strings.TrimSuffix(pattern, "#"))
	}
	return false
}

func isUserAllowed(userID int64) bool {
	allowed := false
	for _, id := range config.AllowedUsers {
		if id == userID { allowed = true; break }
	}
	if !allowed { return false }

	rateLimitMu.Lock()
	defer rateLimitMu.Unlock()
	now := time.Now()
	limit, ok := rateLimit[userID]
	if !ok || now.Sub(limit.windowStart) > config.RateLimitWindow {
		rateLimit[userID] = &userLimit{count: 1, windowStart: now}
		return true
	}
	if limit.count >= config.RateLimitMessages { return false }
	limit.count++
	return true
}

func loadConfig() {
	config.TelegramToken = os.Getenv("TELEGRAM_TOKEN")
	broker := os.Getenv("MQTT_BROKER")
	port := os.Getenv("MQTT_PORT")
	if port == "" { port = "1883" }
	config.MqttBroker = fmt.Sprintf("tcp://%s:%s", broker, port)
	config.MqttTopicInput = os.Getenv("MQTT_TOPIC_INPUT")

	uids := os.Getenv("TELEGRAM_ALLOWED_USER_IDS")
	for _, idStr := range strings.Split(uids, ",") {
		id, _ := strconv.ParseInt(strings.TrimSpace(idStr), 10, 64)
		if id != 0 { config.AllowedUsers = append(config.AllowedUsers, id) }
	}

	config.MqttTopicsOutput = make(map[string][]TargetChat)
	rawTopics := strings.Split(os.Getenv("MQTT_TOPICS_OUTPUT"), ",")
	for _, entry := range rawTopics {
		entry = strings.TrimSpace(entry)
		if entry == "" { continue }

		var sep string
		if strings.Contains(entry, "~") { sep = "~" } else if strings.Contains(entry, ":") { sep = ":" }

		if sep != "" {
			// Используем SplitN(..., 2), чтобы не разрезать отрицательный ID (например -100)
			parts := strings.SplitN(entry, sep, 2)
			topic := parts[0]
			cid, _ := strconv.ParseInt(parts[1], 10, 64)
			config.MqttTopicsOutput[topic] = append(config.MqttTopicsOutput[topic], TargetChat{
				ID:     cid,
				Silent: (sep == "~"),
			})
		}
	}

	rlMsg, _ := strconv.Atoi(os.Getenv("RATE_LIMIT_MESSAGES"))
	rlWin, _ := strconv.Atoi(os.Getenv("RATE_LIMIT_WINDOW_SECONDS"))
	config.RateLimitMessages = rlMsg
	config.RateLimitWindow = time.Duration(rlWin) * time.Second
}

func loadEnv() {
	file, err := os.Open(".env")
	if err != nil { return }
	defer file.Close()
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") { continue }
		parts := strings.SplitN(line, "=", 2)
		if len(parts) == 2 { os.Setenv(parts[0], parts[1]) }
	}
}
