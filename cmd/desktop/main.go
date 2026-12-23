// Настольное приложение Remote Backup: просмотр, извлечение и создание
// архивов приложения (.rbz, формат v3) в стиле файлового архиватора.
package main

import (
	"embed"
	"log"

	"github.com/wailsapp/wails/v3/pkg/application"
)

//go:embed all:assets
var assets embed.FS

//go:embed icon.png
var appIcon []byte

var wailsApp *application.App

func main() {
	wailsApp = application.New(application.Options{
		Name:        "Remote Backup",
		Description: "Просмотр, извлечение и создание архивов Remote Backup (.rbz)",
		Services: []application.Service{
			application.NewService(&App{}),
		},
		Icon: appIcon,
		Assets: application.AssetOptions{
			Handler: application.BundledAssetFileServer(assets),
		},
	})
	wailsApp.Window.NewWithOptions(application.WebviewWindowOptions{
		Title:                      "Remote Backup",
		Width:                      1100,
		Height:                     720,
		MinWidth:                   820,
		MinHeight:                  520,
		URL:                        "/",
		DefaultContextMenuDisabled: true,
	})
	if err := wailsApp.Run(); err != nil {
		log.Fatal(err)
	}
}
