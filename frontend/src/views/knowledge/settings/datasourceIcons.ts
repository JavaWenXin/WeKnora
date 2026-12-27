import feishuIcon from '@/assets/img/datasource-feishu.ico'
import gitlabIcon from '@/assets/img/datasource-gitlab.png'
import larkIcon from '@/assets/img/datasource-lark.svg'
import notionIcon from '@/assets/img/datasource-notion.ico'
import yuqueIcon from '@/assets/img/datasource-yuque.ico'
import rssIcon from '@/assets/img/datasource-rss.svg'
import confluenceIcon from '@/assets/img/datasource-confluence.svg'
import wecomIcon from '@/assets/img/im/wecom.svg'
import dingtalkIcon from '@/assets/img/im/dingtalk.svg'
import imaIcon from '@/assets/img/datasource-ima.png'
import seafileIcon from '@/assets/img/datasource-seafile.png'
import nextcloudIcon from '@/assets/img/datasource-nextcloud.svg'

export const datasourceIconMap: Record<string, string> = {
  feishu: feishuIcon,
  lark: larkIcon,
  // Drive (云盘) connectors reuse the wiki icons - same product, same brand.
  feishu_drive: feishuIcon,
  lark_drive: larkIcon,
  notion: notionIcon,
  yuque: yuqueIcon,
  dingtalk: dingtalkIcon,
  wecom_drive: wecomIcon,
  rss: rssIcon,
  confluence: confluenceIcon,
  git_repo: 'data:image/svg+xml,' + encodeURIComponent(
    '<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24" fill="none" stroke="#e45030" stroke-width="2"><path d="M6 7v10m0-2c0-5 12 0 12-8"/><circle cx="6" cy="5" r="2"/><circle cx="18" cy="5" r="2"/><circle cx="6" cy="19" r="2"/></svg>',
  ),
  gitlab: gitlabIcon,
  ima: imaIcon,
  seafile: seafileIcon,
  nextcloud: nextcloudIcon,
}

export function getDatasourceIconUrl(type: string): string | undefined {
  return datasourceIconMap[type]
}
