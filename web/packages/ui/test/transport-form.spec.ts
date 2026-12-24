import type { Transport } from '@sendplane/api'
import { mount, type VueWrapper } from '@vue/test-utils'
import { describe, expect, it, vi } from 'vitest'

import { transportEndpoint } from '../src/lib/transport.js'
import TransportEditPage from '../src/pages/TransportEditPage.vue'
import { fakeClient, flush, withProvider } from './helpers.js'

const accountId = '0123456789abcdef0123456789abcdef'

const smtp: Transport = {
  id: '0191f3d2-9c4e-7a1b-8f00-2b6c1d8e4a01',
  name: 'Own relay',
  kind: 'smtp',
  host: 'smtp.acme.test',
  port: 587,
  version: 2,
}

const cloudflare: Transport = {
  id: '0191f3d2-9c4e-7a1b-8f00-2b6c1d8e4a02',
  name: 'CF',
  kind: 'cloudflare',
  account_id: accountId,
  has_password: true,
  version: 3,
}

function build(existing?: Transport) {
  const get = vi.fn(async () => existing)
  const post = vi.fn(async () => ({ id: 'new' }))
  const put = vi.fn(async () => existing)
  const client = fakeClient({ get, post, put })
  const wrapper = mount(
    withProvider(TransportEditPage, {
      client,
      locale: 'en',
      navigate: vi.fn(),
      props: { transportId: existing?.id },
    }),
  )
  return { wrapper, post, put }
}

function fieldByLabel(wrapper: VueWrapper, label: string) {
  return wrapper.findAll('.sp-field').find((field) => field.find('label').text().startsWith(label))!
}

async function fill(wrapper: VueWrapper, label: string, value: string) {
  await fieldByLabel(wrapper, label).find('input').setValue(value)
}

async function chooseKind(wrapper: VueWrapper, kind: string) {
  await fieldByLabel(wrapper, 'Type').find('select').setValue(kind)
}

function saveButton(wrapper: VueWrapper) {
  return wrapper.findAll('button').find((button) => button.text() === 'Save')!
}

async function save(wrapper: VueWrapper) {
  await saveButton(wrapper).trigger('click')
  await flush()
}

describe('TransportEditPage form', () => {
  it('posts only the SMTP fields for an SMTP transport', async () => {
    const { wrapper, post } = build()
    await fill(wrapper, 'Name', 'Relay')
    await fill(wrapper, 'Host', 'smtp.acme.test')
    await fill(wrapper, 'Username', 'mailer')
    await fill(wrapper, 'Password', 'secret')
    await save(wrapper)

    expect(post).toHaveBeenCalledWith('/api/v1/transports', {
      body: {
        name: 'Relay',
        host: 'smtp.acme.test',
        port: 587,
        tls: 'starttls',
        username: 'mailer',
        password: 'secret',
        max_conns: 4,
        rate_per_second: 0,
      },
    })
  })

  it('posts only the Cloudflare fields, once all of them are filled', async () => {
    const { wrapper, post } = build()
    // Typed while on SMTP: none of it may leak into the Cloudflare body.
    await fill(wrapper, 'Host', 'smtp.acme.test')
    await chooseKind(wrapper, 'cloudflare')
    expect(wrapper.text()).toContain('only permits transactional mail')
    expect(fieldByLabel(wrapper, 'Host')).toBeUndefined()

    await fill(wrapper, 'Name', 'CF')
    await fill(wrapper, 'Account ID', accountId)
    expect(saveButton(wrapper).attributes('disabled')).toBeDefined()
    await fill(wrapper, 'API token', 'token')
    expect(saveButton(wrapper).attributes('disabled')).toBeUndefined()
    await save(wrapper)

    expect(post).toHaveBeenCalledWith('/api/v1/transports', {
      body: {
        name: 'CF',
        kind: 'cloudflare',
        account_id: accountId,
        password: 'token',
        max_conns: 4,
        rate_per_second: 0,
      },
    })
  })

  it('clears the typed credential when the kind is switched', async () => {
    const { wrapper } = build()
    await fill(wrapper, 'Password', 'smtp-password')
    await chooseKind(wrapper, 'cloudflare')
    expect(
      (fieldByLabel(wrapper, 'API token').find('input').element as HTMLInputElement).value,
    ).toBe('')

    await fill(wrapper, 'API token', 'token')
    await chooseKind(wrapper, 'smtp')
    expect(
      (fieldByLabel(wrapper, 'Password').find('input').element as HTMLInputElement).value,
    ).toBe('')
  })

  it('locks the kind on edit and keeps the stored token when none is typed', async () => {
    const { wrapper, put } = build(cloudflare)
    await flush()

    const select = fieldByLabel(wrapper, 'Type').find('select')
    expect(select.attributes('disabled')).toBeDefined()
    expect((select.element as HTMLSelectElement).value).toBe('cloudflare')
    expect(fieldByLabel(wrapper, 'API token').text()).toContain('leave empty to keep it')
    await save(wrapper)

    expect(put).toHaveBeenCalledWith('/api/v1/transports/{transportId}', {
      params: { path: { transportId: cloudflare.id } },
      body: {
        name: 'CF',
        kind: 'cloudflare',
        account_id: accountId,
        max_conns: 4,
        rate_per_second: 0,
        version: 3,
      },
    })
  })

  it('shows the fields of the kind in the read-only view of a shared transport', async () => {
    const { wrapper } = build({ ...cloudflare, id: 'sys:cf', shared: true })
    await flush()

    const terms = wrapper.findAll('dt').map((term) => term.text())
    expect(terms).toContain('Account ID')
    expect(terms).toContain('Concurrent requests')
    expect(terms).not.toContain('Host')
    expect(terms).not.toContain('Username')
    expect(wrapper.text()).toContain(accountId)
  })
})

describe('transportEndpoint', () => {
  it('labels each kind by the fields it has', () => {
    expect(transportEndpoint(smtp)).toBe('smtp.acme.test:587')
    expect(transportEndpoint(cloudflare)).toBe(`Cloudflare ${accountId}`)
  })
})
