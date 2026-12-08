<!-- Draft for the next release. Fill all three languages — English is
     the main body, Korean/Chinese are collapsed.
     release.sh archives this as v<version>.md on release and resets it. -->

- **Renamed sessions show their new name in notifications**: push notifications and the active sessions list now pick up `/rename` and Claude's AI-generated titles — the same name the session cleaner shows. Names set under a second Claude config folder (e.g. `~/.claude-r2`) count too. A rename made while a session sits idle now appears within seconds instead of after its next turn, and the session's earlier events in the feed take the new name as well.

<details><summary>🇰🇷 한국어</summary>

- **이름 바꾼 세션이 알림에도 새 이름으로 표시**: 푸시 알림과 활성 세션 목록이 `/rename`으로 바꾼 이름과 Claude가 자동 생성한 제목을 읽습니다 — 세션 정리 창과 같은 이름입니다. 두 번째 Claude 설정 폴더(예: `~/.claude-r2`)에서 지정한 이름도 반영됩니다. 대기 중인 세션의 이름을 바꾸면 다음 턴을 기다리지 않고 몇 초 안에 반영되고, 그 세션의 기존 이벤트도 새 이름으로 바뀝니다.

</details>

<details><summary>🇨🇳 简体中文</summary>

- **重命名的会话在通知中显示新名称**：推送通知和活跃会话列表现在会读取 `/rename` 设置的名称以及 Claude 自动生成的标题，与会话清理窗口一致。在第二个 Claude 配置文件夹（例如 `~/.claude-r2`）中设置的名称同样生效。空闲会话重命名后会在几秒内显示，无需等待下一轮对话，该会话之前的事件也会改用新名称。

</details>
