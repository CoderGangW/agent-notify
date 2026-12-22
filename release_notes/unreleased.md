<!-- Draft for the next release. Fill all three languages — English is
     the main body, Korean/Chinese are collapsed.
     release.sh archives this as v<version>.md on release and resets it. -->

- **Model and effort per session or project** — the session window has a Model column, down to the exact version (such as Opus 5.5). Click it, select several rows, or right-click a project to set them in bulk. Sessions running in Ghostty or tmux switch on the spot (or when their current turn ends); those running elsewhere switch once closed and reopened. Ended sessions keep the new model wherever you open them, VS Code included (the transcript is backed up first); effort applies when you resume from the app. Claude Code only.
- **Plan limit alerts** — a notification when a Claude limit reaches 80% and 95%, even with the window closed.
- **Phone alerts through ntfy** — off by default; only titles are sent unless you include the message text.
- **Quieter when you want it** — quiet hours, a "Mute for 1 hour" tray item, and mute per session or project (right-click a session).
- **Waiting reminder** — optionally notify once more when a session still waits for your input.
- **Errors and full context** — Claude Code turns stopped by an API error and automatic compactions now notify.
- Events show how long the task took, and the daily chart shows the average. Alerts that need you have their own sound.
- The menu bar chip can count running sessions. Events can be filtered by project. `agent-notify stats --csv` and `--json` export the history.

<details><summary>🇰🇷 한국어</summary>

- **세션·프로젝트별 모델과 effort** — 세션 창에 모델 열이 생겼습니다. Opus 5.5처럼 버전까지 고를 수 있습니다. 클릭하거나, 여러 행을 선택하거나, 프로젝트를 우클릭해 한 번에 바꿀 수 있습니다. Ghostty·tmux에서 실행 중인 세션은 바로(작업 중이면 끝나는 즉시) 바뀌고, 다른 곳에서 실행 중이면 닫았다가 다시 열 때 바뀝니다. 꺼진 세션은 VS Code를 포함해 어디서 열어도 바뀐 모델로 이어지고(대화 기록은 먼저 백업), effort는 앱에서 이어할 때 적용됩니다. Claude Code 전용입니다.
- **플랜 한도 알림** — 창을 닫아 두어도 Claude 한도가 80%, 95%에 도달하면 알립니다.
- **ntfy 폰 알림** — 기본은 꺼져 있으며, 본문 포함을 켜지 않으면 제목만 보냅니다.
- **조용히 하고 싶을 때** — 방해 금지 시간, 트레이 메뉴의 "1시간 음소거", 세션·프로젝트별 음소거(세션 우클릭)를 추가했습니다.
- **입력 대기 재알림** — 세션이 계속 입력을 기다리면 한 번 더 알리도록 설정할 수 있습니다.
- **오류와 컨텍스트** — API 오류로 중단된 Claude Code 작업과 자동 압축을 알립니다.
- 이벤트에 작업 소요 시간이, 일별 차트에 평균이 표시됩니다. 확인이 필요한 알림은 소리가 다릅니다.
- 메뉴바 칩에 실행 중 세션 수를 표시할 수 있고, 이벤트를 프로젝트별로 거를 수 있습니다. `agent-notify stats --csv`, `--json`으로 기록을 내보냅니다.

</details>

<details><summary>🇨🇳 简体中文</summary>

- **按会话或项目设置模型和 effort** — 会话窗口新增"模型"列，可精确到版本（如 Opus 5.5）。点击它、选择多行，或右键点击项目即可批量设置。在 Ghostty 或 tmux 中运行的会话会立即切换（正在执行任务时则在结束后切换），在其他位置运行的会话会在关闭并重新打开后切换。已结束的会话无论在哪里打开（包括 VS Code）都会使用新模型（会先备份对话记录），effort 则在从应用中恢复时生效。仅支持 Claude Code。
- **套餐额度提醒** — 即使窗口已关闭，Claude 额度达到 80% 和 95% 时也会通知。
- **通过 ntfy 发送手机通知** — 默认关闭；除非选择包含正文，否则只发送标题。
- **需要安静时** — 新增免打扰时段、托盘菜单"静音 1 小时"，以及按会话或项目静音（右键点击会话）。
- **等待输入提醒** — 可设置在会话仍等待输入时再通知一次。
- **错误与上下文** — Claude Code 因 API 错误中断或自动压缩上下文时会通知。
- 事件显示任务用时，每日图表显示平均用时。需要处理的通知使用不同的声音。
- 菜单栏角标可显示运行中的会话数，事件可按项目筛选。`agent-notify stats --csv` 和 `--json` 可导出历史记录。

</details>
