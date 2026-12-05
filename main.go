package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"html"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api"
	"github.com/mmcdole/gofeed"
)

// photoConfigFromURL 兼容旧版 tgbotapi v4.6.4：该版本没有 NewPhoto/FileURL，
// URL 图片需要通过 UseExisting=true + FileID 字段传图片链接。
func photoConfigFromURL(chatID int64, imageURL string) tgbotapi.PhotoConfig {
	photo := tgbotapi.NewPhotoShare(chatID, imageURL)
	return photo
}

var (
	botToken  = flag.String("tg_bot", "", "Telegram bot token")
	channelID = flag.Int64("tg_channel", 0, "Telegram channel id")
	tagRE        = regexp.MustCompile("<[^>]*>")
	scriptStyleRE = regexp.MustCompile("(?is)<script[^>]*>.*?</script>|<style[^>]*>.*?</style>")
	imgRE     = regexp.MustCompile(`(?is)<img[^>]+src=["']([^"']+)["']`)
)

type RSSConfig struct {
	RSSInfo []RSSInfo `json:"rss_info"`
}

type RSSInfo struct {
	Title       string `json:"title"`
	URL         string `json:"url"`
	FullContent bool   `json:"full_content"`
}

type Post struct {
	Title   string
	Link    string
	Source  string
	Summary string
	Image   string
}

func loadRSSConfig(path string) (RSSConfig, error) {
	var config RSSConfig

	file, err := os.Open(path)
	if err != nil {
		return config, fmt.Errorf("打开 RSS 配置文件失败: %w", err)
	}
	defer file.Close()

	decoder := json.NewDecoder(file)
	if err := decoder.Decode(&config); err != nil {
		return config, fmt.Errorf("解析 RSS 配置失败: %w", err)
	}

	var extra interface{}
	if err := decoder.Decode(&extra); err != io.EOF {
		if err == nil {
			return config, errors.New("RSS 配置包含多个 JSON 文档")
		}
		return config, fmt.Errorf("RSS 配置末尾存在无效内容: %w", err)
	}

	if len(config.RSSInfo) == 0 {
		return config, errors.New("RSS 配置 rss_info 为空，请检查 JSON 结构")
	}

	for i, item := range config.RSSInfo {
		if strings.TrimSpace(item.Title) == "" {
			return config, fmt.Errorf("第 %d 个 RSS 源缺少 title", i+1)
		}
		parsed, err := url.ParseRequestURI(strings.TrimSpace(item.URL))
		if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
			return config, fmt.Errorf("RSS 源 %q 的 URL 无效: %q", item.Title, item.URL)
		}
	}

	return config, nil
}

func cleanText(value string) string {
	value = scriptStyleRE.ReplaceAllString(value, " ")
	value = tagRE.ReplaceAllString(value, " ")
	value = html.UnescapeString(value)
	return strings.Join(strings.Fields(value), " ")
}

func truncateText(value string, maxRunes int) string {
	runes := []rune(value)
	if len(runes) <= maxRunes {
		return value
	}
	return string(runes[:maxRunes-1]) + "…"
}

func escapeHTML(value string) string {
	return html.EscapeString(strings.TrimSpace(value))
}

func resolveURL(baseURL, rawURL string) string {
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return ""
	}
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return ""
	}
	base, err := url.Parse(baseURL)
	if err != nil {
		return ""
	}
	return base.ResolveReference(parsed).String()
}

func extractImage(item *gofeed.Item, baseURL string) string {
	if item.Image != nil && item.Image.URL != "" {
		return resolveURL(baseURL, item.Image.URL)
	}
	for _, enclosure := range item.Enclosures {
		if enclosure != nil && strings.HasPrefix(strings.ToLower(enclosure.Type), "image/") {
			return resolveURL(baseURL, enclosure.URL)
		}
	}
	for _, content := range []string{item.Content, item.Description} {
		match := imgRE.FindStringSubmatch(content)
		if len(match) > 1 {
			return resolveURL(baseURL, match[1])
		}
	}
	return ""
}

func fetchPosts(info RSSInfo, parser *gofeed.Parser, start, end time.Time) ([]Post, error) {
	feed, err := parser.ParseURL(info.URL)
	if err != nil {
		return nil, fmt.Errorf("抓取失败: %w", err)
	}

	posts := make([]Post, 0)
	for _, item := range feed.Items {
		if item.PublishedParsed == nil {
			continue
		}
		published := item.PublishedParsed.UTC()
		if published.Before(start) || !published.Before(end) {
			continue
		}

		summary := cleanText(item.Description)
		if summary == "" {
			summary = cleanText(item.Content)
		}
		if summary == "" {
			summary = "点击下方链接阅读原文。"
		}

		posts = append(posts, Post{
			Title:   strings.TrimSpace(item.Title),
			Link:    strings.TrimSpace(item.Link),
			Source:  info.Title,
			Summary: summary,
			Image:   extractImage(item, info.URL),
		})
	}
	return posts, nil
}

// buildCaption 生成 HTML 排版：粗体标题、分段摘要、蓝色来源链接。
// photoCaption=true 时按图片 caption 的 1024 字符上限截断；否则按文字消息 4096 上限。
func buildCaption(post Post, photoCaption bool) string {
	maxSummary := 300
	maxTitle := 180
	if !photoCaption {
		maxSummary = 600
	}

	title := escapeHTML(truncateText(post.Title, maxTitle))
	summary := escapeHTML(truncateText(post.Summary, maxSummary))
	source := escapeHTML(post.Source)
	link := escapeHTML(post.Link)

	body := fmt.Sprintf("<b>%s</b>\n\n%s", title, summary)
	if link != "" {
		body += fmt.Sprintf("\n\n<a href=\"%s\">%s</a>", link, source)
	} else {
		body += fmt.Sprintf("\n\n%s", source)
	}

	if photoCaption {
		body = truncateText(body, 1000)
	} else {
		body = truncateText(body, 4000)
	}
	return body
}

var retryAfterRE = regexp.MustCompile(`(?i)retry after (\d+)`)

func sendMessageWithRetry(bot *tgbotapi.BotAPI, message tgbotapi.Chattable) error {
	for attempt := 1; ; attempt++ {
		_, err := bot.Send(message)
		if err == nil {
			return nil
		}

		match := retryAfterRE.FindStringSubmatch(err.Error())
		if match == nil {
			return err
		}

		seconds, parseErr := time.ParseDuration(match[1] + "s")
		if parseErr != nil {
			return err
		}
		wait := seconds + time.Second
		log.Printf("Telegram 触发限流，等待 %s 后重试（第 %d 次）: %v", wait, attempt, err)
		time.Sleep(wait)
	}
}

func pushPosts(bot *tgbotapi.BotAPI, posts []Post) error {
	var failures []string

	for i, post := range posts {
		if i > 0 {
			time.Sleep(3 * time.Second)
		}

		var message tgbotapi.Chattable
		if post.Image != "" {
			photo := photoConfigFromURL(*channelID, post.Image)
			photo.Caption = buildCaption(post, true)
			photo.ParseMode = tgbotapi.ModeHTML
			message = photo
		} else {
			msg := tgbotapi.NewMessage(*channelID, buildCaption(post, false))
			msg.ParseMode = tgbotapi.ModeHTML
			message = msg
		}

		err := sendMessageWithRetry(bot, message)
		// 图片消息发送失败（防盗链、图片不可访问等）时，自动回退为纯文字消息重发一次。
		if err != nil && post.Image != "" {
			log.Printf("图片推送失败，回退纯文字消息（%d/%d）: %v", i+1, len(posts), err)
			fallback := tgbotapi.NewMessage(*channelID, buildCaption(post, false))
			fallback.ParseMode = tgbotapi.ModeHTML
			err = sendMessageWithRetry(bot, fallback)
		}

		if err != nil {
			failures = append(failures, fmt.Sprintf("第 %d 条消息发送失败: %v", i+1, err))
			log.Printf("Telegram 推送失败（%d/%d）: %v", i+1, len(posts), err)
			continue
		}
		log.Printf("Telegram 推送成功（%d/%d）", i+1, len(posts))
	}

	if len(failures) > 0 {
		return fmt.Errorf("%d/%d 条 Telegram 消息发送失败: %s", len(failures), len(posts), strings.Join(failures, "; "))
	}
	return nil
}

func run() error {
	flag.Parse()
	if strings.TrimSpace(*botToken) == "" || *channelID == 0 {
		return errors.New("缺少 Telegram 配置：请提供 --tg_bot 和 --tg_channel")
	}

	config, err := loadRSSConfig("./rss.json")
	if err != nil {
		return err
	}
	log.Printf("已加载 %d 个 RSS 源", len(config.RSSInfo))

	now := time.Now().UTC()
	end := now.Truncate(time.Hour)
	start := end.Add(-8 * time.Hour)

	parser := gofeed.NewParser()
	parser.Client = &http.Client{Timeout: 30 * time.Second}

	posts := make([]Post, 0)
	var fetchFailures []string
	successCount := 0

	for _, info := range config.RSSInfo {
		sourcePosts, fetchErr := fetchPosts(info, parser, start, end)
		if fetchErr != nil {
			fetchFailures = append(fetchFailures, fmt.Sprintf("%s: %v", info.Title, fetchErr))
			log.Printf("[抓取失败] %s (%s): %v", info.Title, info.URL, fetchErr)
			continue
		}
		successCount++
		posts = append(posts, sourcePosts...)
		withImages := 0
		for _, post := range sourcePosts {
			if post.Image != "" {
				withImages++
			}
		}
		log.Printf("[抓取成功] %s：发现 %d 篇文章，其中 %d 篇有配图", info.Title, len(sourcePosts), withImages)
	}

	log.Printf("RSS 抓取汇总：成功 %d/%d，失败 %d，待推送文章 %d 篇",
		successCount, len(config.RSSInfo), len(fetchFailures), len(posts))

	var pushErr error
	if len(posts) > 0 {
		bot, botErr := tgbotapi.NewBotAPI(*botToken)
		if botErr != nil {
			pushErr = fmt.Errorf("初始化 Telegram Bot 失败: %w", botErr)
		} else {
			pushErr = pushPosts(bot, posts)
		}
	} else {
		log.Printf("本轮没有符合时间范围的新文章")
	}

	var runErrors []string
	if len(fetchFailures) > 0 {
		runErrors = append(runErrors, fmt.Sprintf("RSS 抓取有 %d 个源失败: %s",
			len(fetchFailures), strings.Join(fetchFailures, "; ")))
	}
	if pushErr != nil {
		runErrors = append(runErrors, pushErr.Error())
	}
	if len(runErrors) > 0 {
		return errors.New(strings.Join(runErrors, " | "))
	}

	log.Printf("任务完成：RSS 源全部抓取成功，Telegram 推送流程正常")
	return nil
}

func main() {
	if err := run(); err != nil {
		log.Printf("任务失败: %v", err)
		os.Exit(1)
	}
}
