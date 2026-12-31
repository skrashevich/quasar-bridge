package main

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/skrashevich/quasar-bridge/internal/bridge"
	"github.com/skrashevich/quasar-bridge/internal/llm"
)

func effortPath(configPath string) string {
	return filepath.Join(filepath.Dir(configPath), "reasoning-cache.json")
}

// Explicit diagnostic only. No speaker history, installed tools or private
// prompts are sent. Compare equivalent requests with rotating mode order.
func compareReasoning(ctx context.Context, cfg config, path string) error {
	client := newLLMClient(cfg, os.Getenv("QUASAR_LLM_API_KEY"))
	client.Efforts = llm.LoadEffortCache(path)
	plan, _ := classifierClient(client)(cfg.Routing.Classifier.ClassifierSettings)
	classifier := plan.(*llm.Client)
	run := func(c *llm.Client, system string, trials []llm.EffortTrial) error {
		report, err := c.CompareEfforts(ctx, system, trials)
		data, _ := json.Marshal(report, json.Deterministic(true))
		fmt.Println(string(data))
		if err != nil {
			return err
		}
		return client.Efforts.Save(path)
	}
	var dialogueErr error
	if client.API == "chatgpt" || client.API == "responses" {
		dialogueErr = run(client, "Ты голосовой помощник. Отвечай по-русски кратко без вступления.", []llm.EffortTrial{
			{Prompt: "Сочини две строчки про кота"},
			{Prompt: "Сочини короткий стих про космос"},
			{Prompt: "Придумай короткую шутку про лето"},
		})
	}
	classErr := run(classifier, bridge.DefaultRoutingConfig().Classifier.Prompt, []llm.EffortTrial{
		{Prompt: "Сочини стих про космос", ExpectedRoute: "llm"},
		{Prompt: "Какая сегодня погода", ExpectedRoute: "yandex"},
		{Prompt: "Включи свет в кабинете", ExpectedRoute: "home"},
	})
	return errors.Join(dialogueErr, classErr)
}
