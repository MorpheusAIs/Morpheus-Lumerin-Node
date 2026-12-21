import { useMemo } from 'react';
import styled from 'styled-components';
import {
  IconAlertTriangle,
  IconMessagePlus,
  IconRefresh,
} from '@tabler/icons-react';
import {
  analyzeToolCallMarkup,
  TOOL_MARKUP_REPLY_NOTICE,
} from '../../../../main/src/client/tool-call-markup';
import { ThinkingMessageBody } from './ThinkingMessageBody';

const Notice = styled.div`
  display: flex;
  align-items: flex-start;
  gap: 10px;
  padding: 10px 12px;
  border-radius: 8px;
  border: 1px solid rgba(255, 196, 0, 0.35);
  background: rgba(255, 196, 0, 0.08);
  color: rgba(255, 255, 255, 0.85);
  font-size: 1.3rem;
  line-height: 1.45;

  svg {
    flex-shrink: 0;
    margin-top: 2px;
  }
`;

const NoticeButton = styled.button.attrs({ type: 'button' })`
  display: inline-flex;
  align-items: center;
  gap: 5px;
  margin-top: 8px;
  padding: 4px 10px;
  border-radius: 6px;
  border: 1px solid rgba(255, 255, 255, 0.2);
  background: transparent;
  color: inherit;
  font: inherit;
  cursor: pointer;

  &:disabled {
    opacity: 0.4;
    cursor: not-allowed;
  }
`;

const Unverified = styled.div`
  display: inline-flex;
  align-items: center;
  gap: 5px;
  margin: 8px 0;
  color: rgb(255, 196, 0);
  font-size: 1.1rem;
`;

/**
 * Renders an assistant reply, never showing raw tool-call markup as if it were
 * the answer. A model whose serving stack has no tool parser prints its chat
 * template's call syntax (`<tool_calls>…list_files…</tool_calls>`) as text;
 * Chat cannot run tools, so that is a failed turn, shown as one with a retry.
 * Prose around the markup is kept and the markup itself is dropped.
 *
 * Below the reply it says when NEAR AI's signature could not be confirmed.
 */
export function AssistantReplyBody({
  text,
  onRetry,
  busy,
  unverified,
}: {
  text: string;
  onRetry?: () => void;
  busy?: boolean;
  unverified?: boolean;
}) {
  return (
    <>
      <ReplyText text={text} onRetry={onRetry} busy={busy} />
      {unverified && (
        <Unverified title="The model's signature for this answer could not be confirmed.">
          <IconAlertTriangle size={14} />
          Unverified
        </Unverified>
      )}
    </>
  );
}

/**
 * Says that the node takes no more prompts on the session, because NEAR AI's
 * signature of its last answer was wrong. That answer may not be on screen.
 */
export function BlockedSessionNotice({
  onNewSession,
  busy,
}: {
  onNewSession: () => void;
  busy?: boolean;
}) {
  return (
    <Notice role="alert">
      <IconAlertTriangle size={18} />
      <div>
        <div>
          The last answer of this session has a wrong signature, so the session
          is blocked.
        </div>
        <NoticeButton onClick={onNewSession} disabled={busy}>
          <IconMessagePlus size={14} />
          Close it and open a new one
        </NoticeButton>
      </div>
    </Notice>
  );
}

function ReplyText({
  text,
  onRetry,
  busy,
}: {
  text: string;
  onRetry?: () => void;
  busy?: boolean;
}) {
  const verdict = useMemo(() => analyzeToolCallMarkup(text), [text]);

  if (verdict.markupOnly) {
    return (
      <Notice role="alert" data-testid="tool-markup-notice">
        <IconAlertTriangle size={18} />
        <div>
          <div>{TOOL_MARKUP_REPLY_NOTICE}</div>
          {onRetry && (
            <NoticeButton onClick={onRetry} disabled={busy}>
              <IconRefresh size={14} />
              Retry
            </NoticeButton>
          )}
        </div>
      </Notice>
    );
  }

  return <ThinkingMessageBody text={verdict.found ? verdict.cleaned : text} />;
}
