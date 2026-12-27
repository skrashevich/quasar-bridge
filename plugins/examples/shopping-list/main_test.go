package main

import (
	"fmt"
	"os"
	"strings"
	"testing"
)

func TestShoppingList(t *testing.T) {
	t.Chdir(t.TempDir())
	if err := os.WriteFile("settings.json", []byte(`{"order":"По алфавиту"}`), 0600); err != nil {
		t.Fatal(err)
	}
	check := func(action, text, config, want string) {
		t.Helper()
		input := fmt.Sprintf(`{"version":1,"text":%q,"command":"p.shopping-list.%s","source":"rule"}`, text, action)
		got, err := run(action, strings.NewReader(input), config)
		if got != want || err != nil {
			t.Fatalf("%q: got %q, %v, want %q", text, got, err, want)
		}
	}
	check("list", "Что в моих покупках", "", "Список покупок пуст.")
	check("add", "Добавь в покупки", "", "Назовите одну покупку после команды.")
	check("add", "Добавь в покупки  зелёный чай!", "", "В списке — зелёный чай.")
	check("add", "в список покупок ЗЕЛЕНЫЙ ЧАЙ", "", "Уже в списке — зелёный чай.")
	check("add", "В список покупок бананы", "", "В списке — бананы.")
	check("list", "", "settings.json", "Нужно купить бананы, зелёный чай.")
	check("list", "", "", "Нужно купить зелёный чай, бананы.")
	check("remove", "Вычеркни из покупок чай", "", "Такой покупки в списке нет.")
	check("remove", "Убери из покупок бананы", "", "Вычёркиваю бананы.")
	check("remove", "Вычеркни из покупок зеленый чай", "", "Вычёркиваю зелёный чай.")
	check("list", "", "", "Список покупок пуст.")
	check("add", "Добавь в покупки "+strings.Repeat("ю", 61), "", "Сократите название покупки до 60 символов.")
	for i := range 50 {
		name := fmt.Sprint(i)
		check("add", "В список покупок "+name, "", "В списке — "+name+".")
	}
	check("add", "В список покупок кофе", "", "В списке уже 50 покупок. Сначала вычеркните купленное.")
}

func TestInvalidDataIsPreserved(t *testing.T) {
	t.Chdir(t.TempDir())
	for _, content := range []string{`["сломано"`, `null`, `[""]`} {
		if err := os.WriteFile(filename, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := run("add", strings.NewReader(`{"version":1,"text":"Добавь в покупки чай"}`), ""); err == nil {
			t.Error("expected error")
		}
		if got, err := os.ReadFile(filename); err != nil || string(got) != content {
			t.Fatal("damaged data overwritten")
		}
	}
}
