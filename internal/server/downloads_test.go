package server

import "testing"

func TestDownloadActivityLifecycle(t *testing.T) {
	s := &Server{downloads: map[string]*downloadActivity{}}

	act := s.downloadBegin("c1", 7, "tok", 0)
	if act.Phase != "extracting" || act.FinishedAt != 0 {
		t.Fatalf("начальное состояние активности: %+v", act)
	}
	s.downloadSetSize(act, 1000)
	s.downloadSetPhase(act, "streaming")
	s.downloadAddWritten(act, 400)
	s.downloadAddWritten(act, 100)
	if act.Size != 1000 || act.Written != 500 || act.Phase != "streaming" || act.FinishedAt != 0 {
		t.Fatalf("состояние во время передачи: %+v", act)
	}
	s.downloadFinish(act, "")
	if act.FinishedAt == 0 || act.Phase != "done" || act.Error != "" {
		t.Fatalf("состояние после успешного завершения: %+v", act)
	}
	// Запись завершённого скачивания ещё доступна для опроса статуса.
	if got := s.downloads[downloadKey("c1", 7, "tok")]; got != act {
		t.Fatalf("завершённая активность удалена слишком рано")
	}

	errAct := s.downloadBegin("c1", 8, "tok2", 0)
	s.downloadFinish(errAct, "ошибка извлечения")
	if errAct.Phase != "error" || errAct.Error != "ошибка извлечения" || errAct.FinishedAt == 0 {
		t.Fatalf("состояние после ошибки: %+v", errAct)
	}

	// Новый запуск с тем же ключом заменяет старую запись.
	fresh := s.downloadBegin("c1", 8, "tok2", 5)
	if fresh == errAct || fresh.Phase != "extracting" || fresh.Error != "" {
		t.Fatalf("повторный запуск не заменил активность: %+v", fresh)
	}
}
