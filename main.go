package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api"
	"github.com/mmcdole/gofeed"
)

var (
	botToken  = flag.String("tg_bot", "", "Telegram bot token")
	channelID = flag.Int64("tg_channel", 0, "Telegram channel id")
)

type RSSConfig struct {
	RSSInfo []RSSInfo `json:"rss_info"`
}

type RSSInfo struct {
	Title       string `json:"title"`
	URL         string `json:"url"`
	FullContent bool   `json:"full_content"`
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

	// 确保文件中只有一个 JSON 文档，拒绝尾部拼接的对象或其他内容。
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

func fetchPosts(info RSSInfo, parser *gofeed.Parser, start, end time.Time) ([]string, error) {
	feed, err := parser.ParseURL(info.URL)
	if err != nil {
		return nil, fmt.Errorf("抓取失败: %w", err)
	}

	posts := make([]string, 0)
	for _, item := range feed.Items {
		if item.PublishedParsed == nil {
			continue
		}
		published := item.PublishedParsed.UTC()
		if !published.Before(start) && published.Before(end) {
			posts = append(posts, fmt.Sprintf("%s\n%s", item.Title, item.Link))
		}
	}
	return posts, nil
}

func pushPosts(bot *tgbotapi.BotAPI, messages []string) error {
	var failures []string

	for i, message := range messages {
		_, err := bot.Send(tgbotapi.NewMessage(*channelID, message))
		if err != nil {
			failures = append(failures, fmt.Sprintf("第 %d 篇文章发送失败: %v", i+1, err))
			log.Printf("Telegram 文章发送失败（%d/%d）: %v", i+1, len(messages), err)
			continue
		}

		// 将频道链接作为独立消息发送，使其显示在文章及网页预览卡片之后。
		_, err = bot.Send(tgbotapi.NewMessage(*channelID, "频道：@Jaaleng"))
		if err != nil {
			failures = append(failures, fmt.Sprintf("第 %d 篇文章的频道链接发送失败: %v", i+1, err))
			log.Printf("Telegram 频道链接发送失败（%d/%d）: %v", i+1, len(messages), err)
			continue
		}
		log.Printf("Telegram 推送成功（%d/%d，含频道链接）", i+1, len(messages))
	}

	if len(failures) > 0 {
		return fmt.Errorf("推送过程中有 %d 项失败: %s", len(failures), strings.Join(failures, "; "))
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

	messages := make([]string, 0)
	var fetchFailures []string
	successCount := 0

	for _, info := range config.RSSInfo {
		posts, fetchErr := fetchPosts(info, parser, start, end)
		if fetchErr != nil {
			fetchFailures = append(fetchFailures, fmt.Sprintf("%s: %v", info.Title, fetchErr))
			log.Printf("[抓取失败] %s (%s): %v", info.Title, info.URL, fetchErr)
			continue
		}
		successCount++
		messages = append(messages, posts...)
		log.Printf("[抓取成功] %s：发现 %d 篇符合时间范围的文章", info.Title, len(posts))
	}

	log.Printf("RSS 抓取汇总：成功 %d/%d，失败 %d，待推送文章 %d 篇",
		successCount, len(config.RSSInfo), len(fetchFailures), len(messages))

	var pushErr error
	if len(messages) > 0 {
		bot, botErr := tgbotapi.NewBotAPI(*botToken)
		if botErr != nil {
			pushErr = fmt.Errorf("初始化 Telegram Bot 失败: %w", botErr)
		} else {
			pushErr = pushPosts(bot, messages)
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
